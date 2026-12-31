package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/astralabs/tavilyd/internal/security"
)

// Snapshot identity.
//
// A snapshot is addressed by its capture date: snap:<YYYYMMDD>:<params hash>. That
// is the right key for a replay and the wrong one for an audit trail. Two captures
// of the same query on the same day collide on that key - the second overwrites the
// first - and a third party citing "the snapshot we replayed on the 12th" has no
// stable handle to point at. So every capture also mints a snapshot UID:
//
//	snap_<YYYYMMDD>T<hhmmss>_<16 hex>       e.g. snap_20261229T100412_9f2c1a7d3b4e5f60
//
// The timestamp prefix is not what makes it unique (the 64 random bits are); it
// makes a list of UIDs readable and sortable by eye, which is what an auditor
// actually does with them.
//
// Three records are written per capture, all with SNAPSHOT_TTL so they expire
// together and a replay can never reference metadata that outlived it:
//
//	snapuid:<uid>                   the audit record: uid, date, query, captured_at,
//	                                cache key, params hash, capturing tenant
//	snapidx:<date>:<params hash>    the date's captures, oldest first (bounded)
//	snap:<date>:<params hash>       the payload itself, unchanged
//
// The date key stays exactly as it was: an old deployment's captures replay with no
// UID and no migration step, and a capture made here replays the same way it always
// did. The UID is additive.
//
// Deliberately search-only: extract snapshots are a date-bounded *view* of the page
// cache, not captured records, so there is nothing to identify. Documented in
// DOCS.md rather than faked with a UID that would resolve to nothing.

const (
	// snapshotUIDPrefix marks the value as a snapshot UID rather than a date.
	snapshotUIDPrefix = "snap_"
	// snapshotUIDRandomBytes is the entropy per UID: 64 bits, so a collision inside
	// one deployment's lifetime is not something to plan for. It is still checked.
	snapshotUIDRandomBytes = 8
	// snapshotUIDTimeLayout is the sortable prefix. Seconds, because a UID is an
	// identifier, not a clock: ordering is decided by captured_at, never by the
	// string.
	snapshotUIDTimeLayout = "20060102T150405"
	// snapshotRecordPrefix keys the audit record.
	snapshotRecordPrefix = "snapuid:"
	// snapshotIndexPrefix keys the per-day, per-params list of captures.
	snapshotIndexPrefix = "snapidx:"
	// snapshotIndexMaxEntries bounds that list. The newest captures are what a
	// replay resolves against, and an unbounded list would rewrite a growing value
	// on every capture for the whole of SNAPSHOT_TTL.
	snapshotIndexMaxEntries = 32
	// snapshotUIDAttempts bounds the retry on the (theoretical) UID collision.
	snapshotUIDAttempts = 3
)

// errSnapshotStoreDisabled says the deployment cannot record snapshot identity:
// there is no cache, or SNAPSHOT_TTL is off and no snapshot is captured at all.
var errSnapshotStoreDisabled = errors.New("snapshot metadata store disabled")

// errSnapshotNotFound is the single answer for an unknown, expired or foreign UID.
// It is deliberately the same 404 in all three cases: an id that answers "expired"
// confirms the id exists, which is exactly what a tenant probe wants to know.
var errSnapshotNotFound = Errorf(http.StatusNotFound, "Snapshot not found")

// snapshotUIDPattern is the only shape a UID can have. Validating it before the
// cache is touched keeps garbage out of cache keys and makes a malformed id a 404
// rather than a lookup.
var snapshotUIDPattern = regexp.MustCompile(`^snap_[0-9]{8}T[0-9]{6}_[0-9a-f]{16}$`)

// SnapshotMetadata is the audit view of one capture, returned by
// GET /snapshots/{uid}. It carries provenance, never results: the payload is read
// through /search, the question "which capture was that, and when" is answered here.
type SnapshotMetadata struct {
	SnapshotUID string    `json:"snapshot_uid"`
	SnapshotID  string    `json:"snapshot_id"`
	Query       string    `json:"query"`
	CapturedAt  time.Time `json:"captured_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	CacheKey    string    `json:"cache_key"`
	ParamsHash  string    `json:"params_hash"`
}

// snapshotRecord is what is actually stored: the metadata plus the identity of the
// key that captured it.
//
// Tenant is the SHA-256 fingerprint of the API key (the same fingerprint the key
// store and the usage counters use), never the key itself, and it is not part of
// SnapshotMetadata, so it cannot reach a response by accident. A deployment that
// runs without authentication records "" and keeps the historical behaviour: any
// authenticated caller may read it.
type snapshotRecord struct {
	SnapshotUID string    `json:"snapshot_uid"`
	SnapshotID  string    `json:"snapshot_id"`
	Query       string    `json:"query"`
	CapturedAt  time.Time `json:"captured_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	CacheKey    string    `json:"cache_key"`
	ParamsHash  string    `json:"params_hash"`
	Tenant      string    `json:"tenant,omitempty"`
}

// metadata strips the store-only fields.
func (rec snapshotRecord) metadata() SnapshotMetadata {
	return SnapshotMetadata{
		SnapshotUID: rec.SnapshotUID,
		SnapshotID:  rec.SnapshotID,
		Query:       rec.Query,
		CapturedAt:  rec.CapturedAt,
		ExpiresAt:   rec.ExpiresAt,
		CacheKey:    rec.CacheKey,
		ParamsHash:  rec.ParamsHash,
	}
}

// snapshotIndexEntry is one line of the day's capture list. The record stays the
// source of truth; the entry only makes "the latest capture for this query" findable
// without scanning the cache.
type snapshotIndexEntry struct {
	SnapshotUID string    `json:"uid"`
	CapturedAt  time.Time `json:"captured_at"`
}

type snapshotIndex struct {
	Entries []snapshotIndexEntry `json:"entries"`
}

// snapshotCache is the slice of cache.Cache the metadata store needs. *cache.Cache
// satisfies it unchanged; the interface exists so the store can be exercised without
// a Redis-backed facade.
type snapshotCache interface {
	Get(ctx context.Context, key string) ([]byte, bool)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration)
}

// snapshotStore mints UIDs and keeps the audit records beside the payloads they
// describe, in the same cache and under the same TTL.
type snapshotStore struct {
	cache snapshotCache
	ttl   time.Duration
	now   func() time.Time
	rand  io.Reader
	locks *keyedMutex
}

func newSnapshotStore(c snapshotCache, ttl time.Duration) *snapshotStore {
	return &snapshotStore{
		cache: c,
		ttl:   ttl,
		now:   func() time.Time { return time.Now().UTC() },
		rand:  rand.Reader,
		locks: newKeyedMutex(),
	}
}

// enabled reports whether captures can be recorded at all. A disabled store answers
// every lookup as a miss, which is what a deployment that turned snapshots off
// should do: no UID, no metadata, and a replay that still works.
func (st *snapshotStore) enabled() bool {
	return st != nil && st.cache != nil && st.ttl > 0
}

// Capture mints a UID and stores the audit record for one capture. The returned UID
// is the one quoted to the caller; an error means no UID was recorded and the caller
// must answer without one.
func (st *snapshotStore) Capture(ctx context.Context, rec snapshotRecord) (string, error) {
	if !st.enabled() {
		return "", errSnapshotStoreDisabled
	}
	rec.CapturedAt = st.now()
	rec.ExpiresAt = rec.CapturedAt.Add(st.ttl)
	for attempt := 0; attempt < snapshotUIDAttempts; attempt++ {
		uid, err := newSnapshotUID(rec.CapturedAt, st.rand)
		if err != nil {
			return "", err
		}
		// A collision here means two captures inside the same second drew the same
		// 64 bits. Astronomically unlikely, cheap to rule out, and silently
		// overwriting another capture's record is not an acceptable failure mode.
		if _, exists := st.cache.Get(ctx, snapshotRecordKey(uid)); exists {
			continue
		}
		rec.SnapshotUID = uid
		body, err := json.Marshal(rec)
		if err != nil {
			return "", fmt.Errorf("snapshot record: %w", err)
		}
		st.cache.Set(ctx, snapshotRecordKey(uid), body, st.ttl)
		st.appendToIndex(ctx, rec)
		return uid, nil
	}
	return "", errors.New("snapshot uid collision")
}

// Lookup returns the audit record for one UID. The stored uid has to equal the one
// asked for: a record filed under the wrong key is a corrupted entry, not a hit.
func (st *snapshotStore) Lookup(ctx context.Context, uid string) (snapshotRecord, bool) {
	if !st.enabled() || !validSnapshotUID(uid) {
		return snapshotRecord{}, false
	}
	body, ok := st.cache.Get(ctx, snapshotRecordKey(uid))
	if !ok {
		return snapshotRecord{}, false
	}
	var rec snapshotRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		return snapshotRecord{}, false
	}
	if rec.SnapshotUID != uid {
		return snapshotRecord{}, false
	}
	return rec, true
}

// Latest returns the newest UID captured for a date and parameter set.
//
// "Newest" is decided by captured_at with the UID as the tie-break, never by the
// order of the index, so a replay answers the same UID whichever replica serves it
// and whatever order concurrent captures happened to append in. A capture whose
// record has expired is skipped rather than returned: the UID is only worth naming
// while its metadata is readable.
func (st *snapshotStore) Latest(ctx context.Context, snapshotID, paramsHash string) (string, bool) {
	if !st.enabled() {
		return "", false
	}
	entries, ok := st.readIndex(ctx, snapshotIndexKey(snapshotID, paramsHash))
	if !ok {
		return "", false
	}
	// Newest first, then the first ref whose record still resolves. That is one extra
	// cache read on the replay path in the normal case, and it stays deterministic
	// whatever order the refs were stored in.
	sorted := make([]snapshotIndexEntry, len(entries))
	copy(sorted, entries)
	sort.SliceStable(sorted, func(i, j int) bool { return snapshotEntryNewer(sorted[i], sorted[j]) })
	for _, entry := range sorted {
		rec, ok := st.Lookup(ctx, entry.SnapshotUID)
		if !ok || rec.SnapshotID != snapshotID || rec.ParamsHash != paramsHash {
			continue // expired, corrupt, or filed under another day: keep looking
		}
		return rec.SnapshotUID, true
	}
	return "", false
}

// appendToIndex adds one capture to its day's list under a per-key lock, so two
// concurrent captures cannot each read the list and write back a version missing the
// other. That lock is process-local: two replicas capturing the same query in the
// same instant are last-write-wins on the list, and the record that loses an index
// line stays readable by UID. Stated in DOCS.md instead of pretended away.
//
// Refs are pruned by their own timestamp rather than by reading every record back:
// a capture written at captured_at is alive until captured_at+SNAPSHOT_TTL, so the
// arithmetic cannot drop one that is still readable, and a capture does not pay for
// a read per ref on its own request path. Latest verifies each candidate anyway.
func (st *snapshotStore) appendToIndex(ctx context.Context, rec snapshotRecord) {
	key := snapshotIndexKey(rec.SnapshotID, rec.ParamsHash)
	unlock := st.locks.Lock(key)
	defer unlock()

	previous, _ := st.readIndex(ctx, key)
	entries := make([]snapshotIndexEntry, 0, len(previous)+1)
	for _, entry := range previous {
		if entry.CapturedAt.Add(st.ttl).After(rec.CapturedAt) {
			entries = append(entries, entry)
		}
	}
	entries = append(entries, snapshotIndexEntry{SnapshotUID: rec.SnapshotUID, CapturedAt: rec.CapturedAt})
	// Oldest first, so the cap below drops the head and keeps the newest refs.
	sort.SliceStable(entries, func(i, j int) bool { return snapshotEntryNewer(entries[j], entries[i]) })
	if len(entries) > snapshotIndexMaxEntries {
		entries = entries[len(entries)-snapshotIndexMaxEntries:]
	}
	body, err := json.Marshal(snapshotIndex{Entries: entries})
	if err != nil {
		return
	}
	st.cache.Set(ctx, key, body, st.ttl)
}

// snapshotEntryNewer orders two index refs: later capture first, UID as the
// deterministic tie-break when two captures share a timestamp.
func snapshotEntryNewer(a, b snapshotIndexEntry) bool {
	if !a.CapturedAt.Equal(b.CapturedAt) {
		return a.CapturedAt.After(b.CapturedAt)
	}
	return a.SnapshotUID > b.SnapshotUID
}

func (st *snapshotStore) readIndex(ctx context.Context, key string) ([]snapshotIndexEntry, bool) {
	body, ok := st.cache.Get(ctx, key)
	if !ok {
		return nil, false
	}
	var idx snapshotIndex
	if err := json.Unmarshal(body, &idx); err != nil {
		return nil, false
	}
	return idx.Entries, true
}

// newSnapshotUID builds snap_<20261229T100412>_<16 hex> from the capture time and
// crypto/rand. A rand failure is returned, never papered over with a counter: a
// guessable UID in an audit trail is worse than a missing one.
func newSnapshotUID(at time.Time, rnd io.Reader) (string, error) {
	buf := make([]byte, snapshotUIDRandomBytes)
	if _, err := io.ReadFull(rnd, buf); err != nil {
		return "", fmt.Errorf("snapshot uid: %w", err)
	}
	return snapshotUIDPrefix + at.UTC().Format(snapshotUIDTimeLayout) + "_" + hex.EncodeToString(buf), nil
}

// validSnapshotUID reports whether s is a UID this service could have minted.
func validSnapshotUID(s string) bool { return snapshotUIDPattern.MatchString(s) }

func snapshotRecordKey(uid string) string { return snapshotRecordPrefix + uid }

func snapshotIndexKey(snapshotID, paramsHash string) string {
	return snapshotIndexPrefix + snapshotID + ":" + paramsHash
}

// snapshotTenant is the audit identity of the caller: the fingerprint of the key,
// never the key. An unauthenticated deployment (or one with API_KEY unset) records
// nothing, and its records stay readable to every authenticated caller, which is
// what the research store does with its "anonymous" marker.
func snapshotTenant(ctx context.Context) string {
	key := strings.TrimSpace(APIKeyFromContext(ctx))
	if key == "" || key == "anonymous" {
		return ""
	}
	return security.Fingerprint(key)
}

// snapshotStore is the server's store, or nil when the deployment cannot record
// captures. The instance is created once in NewServer so its per-key lock is shared
// by every capture in the process; a Server assembled without one (a handler test
// with no cache) answers as if snapshots were never captured. Every store method is
// nil-receiver safe, so callers only need the explicit check where a nil store must
// produce a 404 rather than a miss.
func (s *Server) snapshotStore() *snapshotStore { return s.snapshots }

// captureSnapshot stores a freshly computed payload under today's date key and
// records its UID. It is the only place that mints one, so every path that must not
// answer with a UID - a cache hit, ?nocache=1, a partial payload, a replay - simply
// never reaches it.
func (s *Server) captureSnapshot(ctx context.Context, v *ValidatedSearch, raw []byte, payload *searchPayload) string {
	if s.cache == nil || s.cfg == nil || s.cfg.SnapshotTTL <= 0 || len(raw) == 0 {
		return ""
	}
	if payload == nil || payload.Partial {
		return ""
	}
	st := s.snapshotStore()
	if st == nil {
		return ""
	}
	date := time.Now().UTC().Format("20060102")
	paramsHash := snapshotParamsHash(v, s.cfg.CacheVersion)
	cacheKey := snapshotPayloadKey(date, paramsHash)
	s.cache.Set(ctx, cacheKey, raw, s.cfg.SnapshotTTL)
	uid, err := st.Capture(ctx, snapshotRecord{
		SnapshotID: date,
		Query:      v.Query,
		CacheKey:   cacheKey,
		ParamsHash: paramsHash,
		Tenant:     snapshotTenant(ctx),
	})
	if err != nil {
		// The payload is stored and replayable; only the identity is missing. Say so
		// and answer without a UID rather than failing a search that succeeded.
		if s.log != nil {
			s.log.Warn("snapshot uid not recorded", "error", err, "snapshot_id", date)
		}
		return ""
	}
	return uid
}

// latestSnapshotUID names the capture a replay just served.
func (s *Server) latestSnapshotUID(ctx context.Context, v *ValidatedSearch, snapshotID string) string {
	if s.cfg == nil {
		return ""
	}
	uid, ok := s.snapshotStore().Latest(ctx, snapshotID, snapshotParamsHash(v, s.cfg.CacheVersion))
	if !ok {
		return ""
	}
	return uid
}

// HandleSnapshotGet implements GET /snapshots/{uid}.
//
// The credential is the same one a replay needs, checked before anything else so an
// unauthenticated caller learns nothing about the deployment. The body is metadata
// only; the captured results stay behind /search. An unknown, expired or foreign UID
// is the same 404.
func (s *Server) HandleSnapshotGet(w http.ResponseWriter, r *http.Request) {
	if err := s.authenticate(r, ""); err != nil {
		writeError(w, r, err)
		return
	}
	uid := strings.TrimSpace(r.PathValue("uid"))
	st := s.snapshotStore()
	if st == nil || !validSnapshotUID(uid) {
		writeError(w, r, errSnapshotNotFound)
		return
	}
	rec, ok := st.Lookup(r.Context(), uid)
	if !ok {
		writeError(w, r, errSnapshotNotFound)
		return
	}
	// A record captured by another key is not this caller's to read. A record
	// captured with authentication off carries no tenant and stays readable, the way
	// a pre-identity research job does.
	if rec.Tenant != "" && rec.Tenant != snapshotTenant(r.Context()) {
		writeError(w, r, errSnapshotNotFound)
		return
	}
	meta := rec.metadata()
	if meta.ExpiresAt.IsZero() && s.cfg != nil {
		meta.ExpiresAt = meta.CapturedAt.Add(s.cfg.SnapshotTTL)
	}
	// Metadata is per-caller and short-lived by definition: a proxy must not hand one
	// caller's audit record to another.
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, meta)
}

// keyedMutex serialises one index key without serialising every capture in the
// process. Entries are reference counted and dropped when the last holder releases
// them, so the map is bounded by concurrent captures rather than by queries seen.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedLock
}

type keyedLock struct {
	mu   sync.Mutex
	refs int
}

func newKeyedMutex() *keyedMutex {
	return &keyedMutex{locks: make(map[string]*keyedLock)}
}

// Lock acquires the mutex for key and returns its release function.
func (k *keyedMutex) Lock(key string) func() {
	k.mu.Lock()
	l, ok := k.locks[key]
	if !ok {
		l = &keyedLock{}
		k.locks[key] = l
	}
	l.refs++
	k.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		k.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}
