// Package usage stores per-key credit counters and feedback records in Redis.
package usage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Store is a thin Redis wrapper.
type Store struct {
	rdb *redis.Client
	// mu guards downUntil. Usage counters are best-effort metadata, so a write
	// that failed once is not retried on every following request: without this,
	// a deployment with no Redis at all (docker-compose.minimal.yml) pays a dial
	// timeout on the hot path for every request and logs one error per attempt.
	mu        sync.Mutex
	downUntil time.Time
}

// usageRetryInterval is how long a failed write suppresses further writes before
// one request is allowed to probe Redis again.
const usageRetryInterval = 30 * time.Second

// writable reports whether a write should be attempted now.
func (s *Store) writable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !time.Now().Before(s.downUntil)
}

// noteFailure starts the cooldown when a write fails and otherwise returns err
// unchanged, so callers keep the original error for their own logging.
func (s *Store) noteFailure(err error) error {
	if err == nil {
		return nil
	}
	s.mu.Lock()
	s.downUntil = time.Now().Add(usageRetryInterval)
	s.mu.Unlock()
	return err
}

// New builds the store (lazy connection).
func New(redisURL string) (*Store, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	opts.DialTimeout = 500 * time.Millisecond
	opts.ReadTimeout = 500 * time.Millisecond
	opts.WriteTimeout = 500 * time.Millisecond
	return &Store{rdb: redis.NewClient(opts)}, nil
}

// Period selectors accepted by the HTTP layer and the store.
const (
	// PeriodAll is the lifetime counter, i.e. everything ever recorded.
	PeriodAll = "all"
	// PeriodMonth is the calendar month containing "now" (UTC).
	PeriodMonth = "month"
)

// usageKey hashes the API key so Redis never stores plaintext credentials.
func usageKey(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return "usage:v2:" + hex.EncodeToString(sum[:])
}

// usagePeriodKey names the bucket for a specific period label. The lifetime
// counter keeps its original key so existing deployments keep their numbers.
func usagePeriodKey(apiKey, label string) string {
	if label == "" || label == PeriodAll {
		return usageKey(apiKey)
	}
	sum := sha256.Sum256([]byte(apiKey))
	return "usage:v2p:" + hex.EncodeToString(sum[:]) + ":" + label
}

// PeriodLabel resolves a selector to the label used for storage:
//
//	"all"        -> "all"           (lifetime)
//	"month"      -> "2006-01"       (current calendar month, UTC)
//	"2006-01"    -> "2006-01"       (explicit month)
//
// Anything else is rejected, so a typo cannot silently read the wrong bucket.
func PeriodLabel(period string, now time.Time) (string, error) {
	switch strings.ToLower(strings.TrimSpace(period)) {
	case "", PeriodAll, "all-time", "lifetime":
		return PeriodAll, nil
	case PeriodMonth, "current", "this-month":
		return now.UTC().Format("2006-01"), nil
	}
	trimmed := strings.TrimSpace(period)
	if t, err := time.Parse("2006-01", trimmed); err == nil {
		return t.Format("2006-01"), nil
	}
	return "", fmt.Errorf("period must be one of: all, month, YYYY-MM")
}

// PeriodBounds returns the half-open [start, end) window a label covers, which
// is what an invoice line needs. The lifetime bucket has no bounds.
func PeriodBounds(label string, now time.Time) (start, end time.Time, ok bool) {
	if label == "" || label == PeriodAll {
		return time.Time{}, time.Time{}, false
	}
	t, err := time.Parse("2006-01", label)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	start = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0), true
}

// Delta is one atomic batch of per-key counters.
type Delta struct {
	Requests  int64
	Searches  int64
	Extracts  int64
	Maps      int64
	Crawls    int64
	Research  int64
	Credits   int64
	TokensIn  int64
	TokensOut int64
}

// Snapshot is the all-time per-key usage view.
type Snapshot struct {
	Requests  int64 `json:"requests"`
	Searches  int64 `json:"searches"`
	Extracts  int64 `json:"extracts"`
	Maps      int64 `json:"maps"`
	Crawls    int64 `json:"crawls"`
	Research  int64 `json:"research"`
	Credits   int64 `json:"credits"`
	TokensIn  int64 `json:"tokens_in"`
	TokensOut int64 `json:"tokens_out"`
	LastUsed  int64 `json:"last_used,omitempty"`
}

// QuotaAllows reports whether a request costing cost credits fits under limit.
// limit <= 0 disables the quota.
func QuotaAllows(used, limit, cost int64) bool {
	if limit <= 0 {
		return true
	}
	if cost < 0 {
		cost = 0
	}
	return used+cost <= limit
}

// Record atomically increments any non-zero counters for a key. A write that
// follows a failed one is skipped until the cooldown expires.
func (s *Store) Record(ctx context.Context, apiKey string, d Delta) error {
	if s == nil || !s.writable() {
		return nil
	}
	c, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
	defer cancel()
	// Mirror the counters into the calendar-month bucket so /usage can answer
	// "what did I use this month" without any scheduled reset job.
	month := time.Now().UTC().Format("2006-01")
	keys := []string{usageKey(apiKey), usagePeriodKey(apiKey, month)}
	pipe := s.rdb.Pipeline()
	fields := map[string]int64{
		"requests": d.Requests, "searches": d.Searches, "extracts": d.Extracts,
		"maps": d.Maps, "crawls": d.Crawls, "research": d.Research,
		"credits": d.Credits, "tokens_in": d.TokensIn, "tokens_out": d.TokensOut,
	}
	for _, key := range keys {
		for field, n := range fields {
			if n != 0 {
				pipe.HIncrBy(c, key, field, n)
			}
		}
		if d.Requests != 0 {
			pipe.HSet(c, key, "last_used", time.Now().Unix())
		}
	}
	_, err := pipe.Exec(c)
	return s.noteFailure(err)
}

// Snapshot reads the lifetime counters for a key.
func (s *Store) Snapshot(ctx context.Context, apiKey string) (Snapshot, error) {
	return s.SnapshotPeriod(ctx, apiKey, PeriodAll)
}

// SnapshotPeriod reads the counters for one period label ("all" or "2006-01").
func (s *Store) SnapshotPeriod(ctx context.Context, apiKey, label string) (Snapshot, error) {
	var out Snapshot
	if s == nil {
		return out, nil
	}
	c, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	m, err := s.rdb.HGetAll(c, usagePeriodKey(apiKey, label)).Result()
	if err != nil {
		return out, err
	}
	parse := func(field string) int64 {
		n, _ := strconv.ParseInt(m[field], 10, 64)
		return n
	}
	out.Requests, out.Searches, out.Extracts = parse("requests"), parse("searches"), parse("extracts")
	out.Maps, out.Crawls, out.Research = parse("maps"), parse("crawls"), parse("research")
	out.Credits, out.TokensIn, out.TokensOut = parse("credits"), parse("tokens_in"), parse("tokens_out")
	out.LastUsed = parse("last_used")
	return out, nil
}

// Add increments the credit counter for an API key.
func (s *Store) Add(ctx context.Context, apiKey string, credits int) error {
	if credits <= 0 {
		return nil
	}
	return s.Record(ctx, apiKey, Delta{Credits: int64(credits)})
}

// Get returns the credit counter for an API key.
func (s *Store) Get(ctx context.Context, apiKey string) (int64, error) {
	snap, err := s.Snapshot(ctx, apiKey)
	return snap.Credits, err
}

// SaveFeedback stores one feedback payload with a TTL.
func (s *Store) SaveFeedback(ctx context.Context, id string, payload []byte, ttl time.Duration) error {
	if s == nil {
		return fmt.Errorf("usage store unavailable")
	}
	c, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	return s.rdb.Set(c, "feedback:"+id, payload, ttl).Err()
}

// Ping reports availability.
func (s *Store) Ping(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("usage store unavailable")
	}
	c, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	return s.rdb.Ping(c).Err()
}

// Close releases connections.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	return s.rdb.Close()
}
