// Package security contains API-key authentication, per-key rate limiting, the
// SSRF guard used for outbound fetches, and the key store behind the key
// management API.
package security

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

// Why a key store exists at all.
//
// The service used to know exactly as many API keys as the API_KEY environment
// variable listed. Onboarding a customer therefore meant editing a file on the
// host and restarting the process, which is both downtime and an operation that
// cannot be delegated. Worse, a key was only a string: there was nowhere to put
// a label, a creation date, a per-key credit limit or the fact that the key had
// been revoked while the old value was still lying around in someone's .env.
//
// This file is the smallest thing that fixes that without inventing a second
// system of record. Keys are records; records live in Redis next to the usage
// counters that already reference them by fingerprint. The environment keys stay
// valid as *bootstrap* keys, because locking the operator out of their own API by
// migrating is a real risk and a boring one to avoid.

// KeyRecord is one API key as it is stored. The secret itself is never part of
// it: the record is addressed by the SHA-256 of the token, so a Redis dump leaks
// labels and dates, not credentials.
type KeyRecord struct {
	// ID is the fingerprint the record is stored under (hex SHA-256 of the
	// token, truncated to keyIDLen characters).
	ID string `json:"id"`
	// Label is the human name shown in the dashboard: "acme-prod", "laptop".
	Label string `json:"label"`
	// CreatedAt is when the key was issued.
	CreatedAt time.Time `json:"created_at"`
	// LastSeen is the last request that authenticated with this key. It is
	// written lazily, at most once per lastSeenResolution, because a write per
	// request would turn a read-mostly path into a Redis firehose.
	LastSeen time.Time `json:"last_seen,omitempty"`
	// Revoked keys stay in the store on purpose: their usage counters and their
	// invoices still exist, and an operator needs to see what happened.
	Revoked   bool      `json:"revoked,omitempty"`
	RevokedAt time.Time `json:"revoked_at,omitempty"`
	// CreditLimit is reserved for the per-key quota override that lands with the
	// billing work. 0 means "fall back to the service-wide limit".
	CreditLimit int64 `json:"credit_limit,omitempty"`
	// RateLimitRPS and RateLimitBurst give this key a token bucket of its own.
	// 0 in either field means "inherit RATE_LIMIT_RPS / RATE_LIMIT_BURST", which
	// is what every record written before this feature has, so an old record
	// cannot be read as "unlimited".
	RateLimitRPS   float64 `json:"rate_limit_rps,omitempty"`
	RateLimitBurst int     `json:"rate_limit_burst,omitempty"`
}

// Bounds on a per-key override.
//
// The floor is 0.1 rps (one request every ten seconds), which is what a trial or a
// per-customer batch key is actually issued with, and the ceiling is far above what
// one deployment serves, so a mistake is a 400 rather than a key nobody can use.
const (
	MinKeyRateLimitRPS   = 0.1
	MaxKeyRateLimitRPS   = 1000.0
	MinKeyRateLimitBurst = 1
	MaxKeyRateLimitBurst = 10000
)

// KeyRateLimit is the per-key token bucket recorded when a key is issued.
//
// The zero value means "no override": the key is limited by the service-wide
// RATE_LIMIT_RPS/RATE_LIMIT_BURST like every other key. RPS > 0 with Burst == 0
// keeps the service-wide burst, so a caller who only cares about the sustained rate
// does not have to know the deployment's burst size.
type KeyRateLimit struct {
	// RPS is the sustained refill rate, in requests per second.
	RPS float64
	// Burst is the bucket size. 0 inherits the service-wide burst.
	Burst int
}

// Validate reports why a per-key budget cannot be stored, wrapped in ErrKeyInvalid
// so both the HTTP layer and any other caller answer 400 by type.
//
// It lives here, not in the handler, because a limit that cannot be enforced is a
// bad record: the store is the last place that can refuse to write it.
func (l KeyRateLimit) Validate() error {
	// NaN and Inf survive the range comparisons below, and both would produce a
	// bucket that never refills. JSON cannot encode them, so this is for Go callers.
	if math.IsNaN(l.RPS) || math.IsInf(l.RPS, 0) ||
		l.RPS < 0 || (l.RPS > 0 && l.RPS < MinKeyRateLimitRPS) || l.RPS > MaxKeyRateLimitRPS {
		return fmt.Errorf("%w: rate_limit_rps must be between %g and %g",
			ErrKeyInvalid, MinKeyRateLimitRPS, MaxKeyRateLimitRPS)
	}
	if l.Burst < 0 || l.Burst > MaxKeyRateLimitBurst {
		return fmt.Errorf("%w: rate_limit_burst must be between %d and %d",
			ErrKeyInvalid, MinKeyRateLimitBurst, MaxKeyRateLimitBurst)
	}
	// A burst without a rate is not an override: the key would keep the
	// service-wide rate, and silently ignoring half a request is worse than a 400.
	if l.RPS <= 0 && l.Burst > 0 {
		return fmt.Errorf("%w: rate_limit_burst requires rate_limit_rps", ErrKeyInvalid)
	}
	return nil
}

const (
	// keyIDLen is how much of the SHA-256 hex digest identifies a key. Sixteen
	// hex characters is 64 bits: collision-free in practice for a few thousand
	// keys and short enough to quote in a support ticket. The *stored field* is
	// the same value, deliberately, so the id in `GET /keys` is the id in
	// `GET /usage`.
	keyIDLen = 16

	// keySecretBytes is the entropy behind a generated key. 24 bytes (192 bits)
	// is more than enough and keeps the token short enough to paste.
	keySecretBytes = 24

	// storeFieldVersion is part of the Redis hash name so a future incompatible
	// change can ship without rewriting live records in place.
	storeFieldVersion = "apikeys:v1"

	// storeSeenField holds last_seen separately from the records. Writing it
	// into the record would mean a last_seen update rewrites Revoked and
	// RevokedAt from whatever copy the replica had in memory, so a replica that
	// had not yet seen a revocation could undo it. One field, one write, no
	// shared state to corrupt.
	storeSeenField = "apikeys:v1:seen"
)

// Errors the API layer maps onto HTTP status codes.
var (
	// ErrKeyNotFound is returned by Revoke for an unknown id.
	ErrKeyNotFound = errors.New("api key not found")
	// ErrKeyStoreFull is returned when the configured key cap is reached.
	ErrKeyStoreFull = errors.New("api key limit reached")
	// ErrKeyStoreUnavailable is returned when Redis cannot serve the store.
	ErrKeyStoreUnavailable = errors.New("api key store unavailable")
	// ErrKeyInvalid marks a caller mistake (a missing or unusable label). It
	// exists so the HTTP layer can answer 400 by type instead of by matching
	// strings in whatever the storage driver happened to say.
	ErrKeyInvalid = errors.New("invalid api key request")
)

// SeenBackend is the optional refinement of KeyBackend: a backend that can record
// "last seen" as a field of its own instead of rewriting the whole record.
//
// It matters for correctness, not for speed. Save writes a complete record, so a
// background LastSeen write carries the Revoked flag this replica happened to
// have in memory; if another replica revoked the key in between, that save
// resurrects it. A backend that implements this interface is asked for the
// field-level write and the problem disappears. Backends that do not implement
// it still work: the fallback and its window are documented on touch.
type SeenBackend interface {
	// TouchSeen records when a key was last used. It must not touch any other
	// field of the record.
	TouchSeen(ctx context.Context, id string, at time.Time) error
}

// KeyBackend is the storage primitive the store needs. Redis implements it; the
// tests use an in-memory map, which is why the store itself is testable without a
// Redis server and why the interface is this small: four methods, no transactions,
// no scripting.
type KeyBackend interface {
	// Save persists one record, overwriting any previous value for rec.ID.
	Save(ctx context.Context, rec KeyRecord) error
	// Load returns every record keyed by record id.
	Load(ctx context.Context) (map[string]KeyRecord, error)
	// Delete removes one record. It is only used when the operator asks for the
	// record to disappear entirely; normal revocation flips a flag.
	Delete(ctx context.Context, id string) error
}

// Config is the subset of configuration the store needs. Passing a struct rather
// than the whole config keeps the store unaware of unrelated settings and keeps
// the tests free of a 90-field literal.
type Config struct {
	// Prefix starts every generated key. It makes a leaked key obvious in a log
	// line and gives support something to pattern-match on.
	Prefix string
	// CacheTTL is how long a loaded snapshot is trusted before Redis is read
	// again. This is the revocation latency: a revoked key keeps working for at
	// most this long.
	CacheTTL time.Duration
	// MaxKeys caps how many records the store will hold, counting revoked ones.
	MaxKeys int
}

// KeyStore issues, lists and revokes API keys.
//
// The store keeps an in-process snapshot of every record so that authentication
// stays a map lookup instead of a Redis round trip on the request path. The
// snapshot is refreshed when it is older than CacheTTL, and loadGroup collapses the
// burst of requests that follows an expiry into one Redis read rather than a
// hundred.
type KeyStore struct {
	backend KeyBackend
	cfg     Config
	log     *slog.Logger

	mu       sync.Mutex
	snapshot map[string]KeyRecord
	loadedAt time.Time

	// lastSeen remembers, per key, when we last wrote LastSeen, so the write is
	// rate limited without another Redis read.
	lastSeen sync.Map // map[string]time.Time

	// loadGroup collapses a burst of stale reads into one backend round trip.
	// The snapshot is refreshed outside s.mu on purpose (a slow Redis must not
	// block authentication), so without this every caller that finds the
	// snapshot stale pays for its own Load.
	loadGroup singleflight.Group

	up atomic.Bool
}

// NewKeyStore wires a backend into a store and loads the first snapshot. A failure
// to load is not fatal: the service keeps running on the bootstrap environment
// keys and the store recovers on the next refresh. That is the same posture the
// cache and usage counters take, and it means a Redis restart cannot lock every
// customer out at once.
func NewKeyStore(backend KeyBackend, cfg Config, log *slog.Logger) *KeyStore {
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = 30 * time.Second
	}
	if cfg.MaxKeys <= 0 {
		cfg.MaxKeys = 500
	}
	if cfg.Prefix == "" {
		cfg.Prefix = "tvly-"
	}
	s := &KeyStore{backend: backend, cfg: cfg, log: log}
	// Best effort warm-up; the error is reported by the caller through Health.
	_ = s.load(context.Background())
	return s
}

// Health reports whether the store can currently be trusted. The /health endpoint
// surfaces it so an operator sees a Redis problem even though requests keep being
// served from the snapshot.
func (s *KeyStore) Health(ctx context.Context) error {
	if s == nil || s.backend == nil {
		return ErrKeyStoreUnavailable
	}
	if !s.up.Load() {
		return ErrKeyStoreUnavailable
	}
	return nil
}

// Close releases the backend. It is safe on a nil store so shutdown code does not
// need a branch per optional component.
func (s *KeyStore) Close() error {
	if s == nil || s.backend == nil {
		return nil
	}
	if closer, ok := s.backend.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// Create issues a new key with the service-wide rate limit and quota, and returns
// the plaintext token alongside the record.
//
// The token is returned exactly once, here. Nothing else in the service can
// recover it: only its fingerprint is stored, which is why losing the response
// means revoking the key and issuing another. That is intentional.
func (s *KeyStore) Create(ctx context.Context, label string, creditLimit int64) (string, KeyRecord, error) {
	return s.CreateWithRateLimit(ctx, label, creditLimit, KeyRateLimit{})
}

// CreateWithRateLimit is Create for a key that carries its own token bucket.
//
// It is a separate method rather than a wider Create so the callers that do not care
// about overrides - tests, bootstrap tooling - keep compiling against the same three
// arguments, and so reading a call site says whether the key has a budget of its
// own.
func (s *KeyStore) CreateWithRateLimit(ctx context.Context, label string, creditLimit int64, limit KeyRateLimit) (string, KeyRecord, error) {
	if s == nil || s.backend == nil {
		return "", KeyRecord{}, ErrKeyStoreUnavailable
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return "", KeyRecord{}, fmt.Errorf("%w: label is required", ErrKeyInvalid)
	}
	if err := limit.Validate(); err != nil {
		return "", KeyRecord{}, err
	}

	current, err := s.recordsAuthoritative(ctx)
	if err != nil {
		return "", KeyRecord{}, err
	}
	if len(current) >= s.cfg.MaxKeys {
		return "", KeyRecord{}, ErrKeyStoreFull
	}

	token, err := generateToken(s.cfg.Prefix)
	if err != nil {
		return "", KeyRecord{}, fmt.Errorf("generate key: %w", err)
	}
	rec := KeyRecord{
		ID:             Fingerprint(token),
		Label:          label,
		CreatedAt:      nowStamp(),
		CreditLimit:    creditLimit,
		RateLimitRPS:   limit.RPS,
		RateLimitBurst: limit.Burst,
	}
	if err := s.backend.Save(ctx, rec); err != nil {
		return "", KeyRecord{}, fmt.Errorf("%w: %w", ErrKeyStoreUnavailable, err)
	}

	// Make the new key usable immediately rather than after the cache expires:
	// a customer that cannot use a key for 30 seconds files a ticket.
	s.mu.Lock()
	if s.snapshot == nil {
		s.snapshot = map[string]KeyRecord{}
	}
	s.snapshot[rec.ID] = rec
	s.loadedAt = time.Now()
	s.mu.Unlock()

	// No s.up.Store(true) here: a successful write says nothing about the read
	// path, and /health must keep reporting a failing Load instead of clearing the
	// flag because someone happened to create a key.
	if s.log != nil {
		s.log.Info("api key created", "key_id", rec.ID, "label", rec.Label,
			"rate_limit_rps", rec.RateLimitRPS, "rate_limit_burst", rec.RateLimitBurst)
	}
	return token, rec, nil
}

// List returns every record, newest first. It never includes a secret because the
// secrets are not stored.
func (s *KeyStore) List(ctx context.Context) ([]KeyRecord, error) {
	if s == nil || s.backend == nil {
		return nil, ErrKeyStoreUnavailable
	}
	recs, err := s.recordsAuthoritative(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]KeyRecord, 0, len(recs))
	for _, rec := range recs {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// Revoke marks a key unusable while keeping its history.
//
// Revocation is visible to authentication as soon as the snapshot is replaced,
// which happens here: the operator should not have to wait CacheTTL for a key
// they just killed. It also works from any replica, because the id is looked up
// after a fresh read rather than in whatever this process had cached.
func (s *KeyStore) Revoke(ctx context.Context, id string) (KeyRecord, error) {
	if s == nil || s.backend == nil {
		return KeyRecord{}, ErrKeyStoreUnavailable
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return KeyRecord{}, ErrKeyNotFound
	}
	recs, err := s.recordsAuthoritative(ctx)
	if err != nil {
		return KeyRecord{}, err
	}
	rec, ok := recs[id]
	if !ok {
		return KeyRecord{}, ErrKeyNotFound
	}
	if rec.Revoked {
		return rec, nil // idempotent: revoking twice is not an error
	}
	rec.Revoked = true
	rec.RevokedAt = nowStamp()
	if err := s.backend.Save(ctx, rec); err != nil {
		return KeyRecord{}, fmt.Errorf("%w: %w", ErrKeyStoreUnavailable, err)
	}
	s.mu.Lock()
	if s.snapshot != nil {
		s.snapshot[rec.ID] = rec
	}
	s.mu.Unlock()
	if s.log != nil {
		s.log.Info("api key revoked", "key_id", rec.ID, "label", rec.Label)
	}
	return rec, nil
}

// Lookup returns the record behind a live token, and whether the token belongs to
// one at all.
//
// Valid is this without the record. Authentication needs the record, because the
// per-key rate limit is a field on it: reading it through Valid and then again
// through a second method would cost two snapshot lookups on every request.
func (s *KeyStore) Lookup(ctx context.Context, token string) (KeyRecord, bool) {
	if s == nil || s.backend == nil || token == "" {
		return KeyRecord{}, false
	}
	recs, err := s.records(ctx)
	if err != nil {
		return KeyRecord{}, false
	}
	rec, ok := recs[Fingerprint(token)]
	if !ok || rec.Revoked {
		return KeyRecord{}, false
	}
	s.touch(rec)
	return rec, true
}

// Valid reports whether a presented token belongs to a live managed key.
//
// The lookup is a map hit on a hash of the token, so a caller learns nothing from
// timing and an unknown token costs one SHA-256.
func (s *KeyStore) Valid(ctx context.Context, token string) bool {
	_, ok := s.Lookup(ctx, token)
	return ok
}

// touch records LastSeen at most once per lastSeenResolution per key. It runs in
// the background: authentication must not wait for a write.
//
// A backend that implements SeenBackend gets a field-level write, which cannot
// disturb anything else. The fallback rewrites the whole record, and that is
// last-write-wins: the copy being saved is the one this replica authenticated
// against, so a revoke that landed elsewhere in the meantime would be undone by
// a last_seen update. The Redis backend implements SeenBackend for exactly that
// reason; the fallback exists for in-memory and third-party backends, where the
// window is a few microseconds rather than a network round trip.
func (s *KeyStore) touch(rec KeyRecord) {
	const lastSeenResolution = 10 * time.Minute
	now := time.Now()
	if prev, ok := s.lastSeen.Load(rec.ID); ok {
		if t, ok := prev.(time.Time); ok && now.Sub(t) < lastSeenResolution {
			return
		}
	}
	s.lastSeen.Store(rec.ID, now)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		at := now.UTC()
		if seen, ok := s.backend.(SeenBackend); ok {
			if err := seen.TouchSeen(ctx, rec.ID, at); err != nil && s.log != nil {
				s.log.Debug("api key last_seen not recorded", "key_id", rec.ID, "error", err)
			}
			return
		}
		rec.LastSeen = at
		if err := s.backend.Save(ctx, rec); err != nil && s.log != nil {
			s.log.Debug("api key last_seen not recorded", "key_id", rec.ID, "error", err)
		}
	}()
}

// fresh returns the cached snapshot when it is still inside the cache window, and
// nil when it is missing or stale. Reading it is one mutex acquisition.
func (s *KeyStore) fresh() map[string]KeyRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snapshot != nil && time.Since(s.loadedAt) < s.cfg.CacheTTL {
		return s.snapshot
	}
	return nil
}

// load reads every record from the backend and replaces the snapshot.
func (s *KeyStore) load(ctx context.Context) error {
	if s == nil || s.backend == nil {
		return ErrKeyStoreUnavailable
	}
	loaded, err := s.backend.Load(ctx)
	if err != nil {
		s.up.Store(false)
		if s.log != nil {
			s.log.Warn("api key store unavailable, managed keys are not accepted", "error", err)
		}
		return fmt.Errorf("%w: %w", ErrKeyStoreUnavailable, err)
	}
	s.mu.Lock()
	s.snapshot = loaded
	s.loadedAt = time.Now()
	s.mu.Unlock()
	s.up.Store(true)
	return nil
}

// records returns the snapshot, reloading it when it is stale. It is what
// authentication uses on every request.
func (s *KeyStore) records(ctx context.Context) (map[string]KeyRecord, error) {
	if snap := s.fresh(); snap != nil {
		return snap, nil
	}

	s.mu.Lock()
	stale := s.snapshot
	s.mu.Unlock()

	// One load per burst. The freshness check is repeated *inside* the group, which
	// is the part that matters: without it, a caller that arrives just after the
	// leader finished does its own Load, so a burst of 32 produced 7 reads instead
	// of one. Waiting callers share the leader's outcome.
	_, err, _ := s.loadGroup.Do(storeFieldVersion, func() (any, error) {
		if snap := s.fresh(); snap != nil {
			return snap, nil
		}
		return nil, s.load(ctx)
	})
	if err != nil {
		// A stale snapshot is still a useful one: an existing customer keeps
		// working through a Redis blip, a new key waits.
		if stale != nil {
			return stale, nil
		}
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshot, nil
}

// recordsAuthoritative reloads before answering, and it is what the three
// administrative operations use instead of records.
//
// The cache exists to keep authentication off Redis; it must not be allowed to
// decide an operator action. Without this, a key issued on replica A cannot be
// revoked on replica B until B's snapshot expires: B loads its map before the
// create happened, finds no such id, and answers 404 for up to KEY_CACHE_TTL.
// The same staleness would hide a fresh key from GET /keys and would let two
// replicas create past MAX_API_KEYS each on their own cached count.
//
// The read is deliberately *not* collapsed through loadGroup: an operator call must
// never be answered by a load another caller started a moment earlier, because that
// load may predate the change being acted on. These are rare, explicit actions, so
// one round trip each is the right price.
//
// An unreachable backend is an error here rather than a stale answer: telling an
// operator "revoked" while storage still holds the key would be worse than the 503
// they get instead.
func (s *KeyStore) recordsAuthoritative(ctx context.Context) (map[string]KeyRecord, error) {
	if err := s.load(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshot, nil
}

// nowStamp is the timestamp every record carries.
//
// Microsecond precision, not nanosecond: that is what a Postgres timestamptz keeps,
// and a record that changes when it is read back turns an idempotent revoke into a
// different answer on the second call. Redis would happily store nanoseconds; the
// lower precision is the one both stores agree on.
func nowStamp() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

// Fingerprint is the identity of a key everywhere in the service: the record id,
// the usage counter suffix and the value in the request context.
//
// The same function has to be used by all three or `GET /usage` would report a
// different key than `GET /keys` lists.
func Fingerprint(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])[:keyIDLen]
}

// generateToken returns prefix + 48 hex characters of crypto randomness.
func generateToken(prefix string) (string, error) {
	buf := make([]byte, keySecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}

// ---------------------------------------------------------------------------
// Redis backend
// ---------------------------------------------------------------------------

// RedisKeyBackend stores every record as a field in one hash.
//
// One hash instead of a key per record is a deliberate simplification: the store
// is read in full on every refresh anyway (a few hundred records at most), and
// HGETALL is one round trip instead of a SCAN. It also means load, save and delete
// are all single commands, so there is no partial state to reconcile.
type RedisKeyBackend struct {
	rdb *redis.Client
}

// NewRedisKeyBackend builds the backend from a Redis URL, using the same short
// timeouts as the rest of the service so a dead Redis fails fast instead of
// holding request goroutines.
func NewRedisKeyBackend(redisURL string) (*RedisKeyBackend, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	opts.DialTimeout = 500 * time.Millisecond
	opts.ReadTimeout = 500 * time.Millisecond
	opts.WriteTimeout = 500 * time.Millisecond
	return &RedisKeyBackend{rdb: redis.NewClient(opts)}, nil
}

// Save writes one record as JSON under its id.
func (b *RedisKeyBackend) Save(ctx context.Context, rec KeyRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	c, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
	defer cancel()
	return b.rdb.HSet(c, storeFieldVersion, rec.ID, raw).Err()
}

// Load reads every record plus the separate last_seen hash, and merges the two.
// A missing hash is an empty store, not an error.
//
// Both reads go out in one pipeline: this runs on the authentication path (once
// per CacheTTL), so it must not cost two round trips.
func (b *RedisKeyBackend) Load(ctx context.Context) (map[string]KeyRecord, error) {
	c, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
	defer cancel()
	pipe := b.rdb.Pipeline()
	recsCmd := pipe.HGetAll(c, storeFieldVersion)
	seenCmd := pipe.HGetAll(c, storeSeenField)
	if _, err := pipe.Exec(c); err != nil {
		return nil, err
	}
	raw, err := recsCmd.Result()
	if err != nil {
		return nil, err
	}
	seen, err := seenCmd.Result()
	if err != nil {
		return nil, err
	}
	out := make(map[string]KeyRecord, len(raw))
	for id, blob := range raw {
		var rec KeyRecord
		if err := json.Unmarshal([]byte(blob), &rec); err != nil {
			// A corrupt record must not take the whole store down: skip it and
			// let the operator notice the missing key.
			continue
		}
		// last_seen lives in its own field, so it is authoritative here even when
		// the record predates this change.
		if v, ok := seen[id]; ok {
			if at, perr := time.Parse(time.RFC3339Nano, v); perr == nil {
				rec.LastSeen = at
			}
		}
		out[id] = rec
	}
	return out, nil
}

// TouchSeen records last_seen without touching the record itself.
//
// This is the method that makes a background last_seen write safe: it cannot
// clear a Revoked flag, so two replicas cannot fight over one record with a
// last-write-wins Save.
func (b *RedisKeyBackend) TouchSeen(ctx context.Context, id string, at time.Time) error {
	if b == nil || b.rdb == nil || id == "" {
		return nil
	}
	c, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
	defer cancel()
	return b.rdb.HSet(c, storeSeenField, id, at.UTC().Format(time.RFC3339Nano)).Err()
}

// Delete removes a record permanently. The API uses Revoke; this exists for the
// cleanup path an operator runs by hand.
func (b *RedisKeyBackend) Delete(ctx context.Context, id string) error {
	c, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
	defer cancel()
	pipe := b.rdb.Pipeline()
	pipe.HDel(c, storeFieldVersion, id)
	// The separate last_seen field has to go with the record, or a reissued id
	// would inherit a stale timestamp.
	pipe.HDel(c, storeSeenField, id)
	_, err := pipe.Exec(c)
	return err
}

// Close releases the Redis pool.
func (b *RedisKeyBackend) Close() error {
	if b == nil || b.rdb == nil {
		return nil
	}
	return b.rdb.Close()
}
