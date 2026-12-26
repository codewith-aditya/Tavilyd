package security

import (
	"context"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// RateLimiter applies an independent token bucket per API key.
type RateLimiter struct {
	mu         sync.Mutex
	limit      rate.Limit
	burst      int
	ttl        time.Duration
	pruneEvery time.Duration
	lastPrune  time.Time
	now        func() time.Time
	buckets    map[string]*bucket
}

type bucket struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// NewRateLimiter builds a limiter; rps <= 0 disables limiting (Allow always
// returns true). ttl controls how long idle buckets are retained.
func NewRateLimiter(rps float64, burst int, ttl time.Duration) *RateLimiter {
	every := ttl / 2
	if every < 5*time.Second {
		every = 5 * time.Second
	}
	return &RateLimiter{
		limit:      rate.Limit(rps),
		burst:      burst,
		ttl:        ttl,
		pruneEvery: every,
		now:        time.Now,
		buckets:    make(map[string]*bucket),
	}
}

// Enabled reports whether limiting is active.
func (r *RateLimiter) Enabled() bool { return r != nil && r.limit > 0 }

// Allow consumes one token for key. When refused it returns a Retry-After hint.
//
// The context is accepted and ignored: this bucket lives in memory, so there is
// nothing that can block. The parameter exists because the shared Redis limiter
// implements the same interface and does need it.
func (r *RateLimiter) Allow(_ context.Context, key string) (bool, time.Duration) {
	if !r.Enabled() {
		return true, 0
	}
	r.mu.Lock()
	b, ok := r.buckets[key]
	now := r.now()
	if !ok {
		b = &bucket{limiter: rate.NewLimiter(r.limit, r.burst)}
		r.buckets[key] = b
	}
	b.lastSeen = now
	// Pruning scans every bucket; doing it per request made Allow O(n) on a path
	// that is supposed to be cheap.
	if r.ttl > 0 && (r.lastPrune.IsZero() || now.Sub(r.lastPrune) >= r.pruneEvery) {
		r.pruneLocked(now)
		r.lastPrune = now
	}
	r.mu.Unlock()

	if b.limiter.AllowN(now, 1) {
		return true, 0
	}
	res := b.limiter.ReserveN(now, 1)
	delay := res.DelayFrom(now)
	res.CancelAt(now)
	if delay <= 0 {
		delay = time.Second
	}
	return false, delay
}

// pruneLocked drops buckets idle longer than ttl to bound memory.
func (r *RateLimiter) pruneLocked(now time.Time) {
	if r.ttl <= 0 {
		return
	}
	for k, b := range r.buckets {
		if now.Sub(b.lastSeen) > r.ttl {
			delete(r.buckets, k)
		}
	}
}
