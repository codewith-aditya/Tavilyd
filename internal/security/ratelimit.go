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
	// limit and burst are what the bucket was built with, so a key whose override
	// differs from the service-wide values gets a bucket of its own shape and a
	// changed override replaces it instead of being silently ignored.
	limit rate.Limit
	burst int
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

// Allow consumes one token for key using the service-wide budget.
//
// The context is accepted and ignored: this bucket lives in memory, so there is
// nothing that can block. The parameter exists because the shared Redis limiter
// implements the same interface and does need it.
func (r *RateLimiter) Allow(_ context.Context, key string) (bool, time.Duration) {
	return r.allow(key, r.limit, r.burst)
}

// AllowWith consumes one token for key from a bucket built from the key's own
// rate limit, which is what POST /keys records.
//
// A zero rps or burst means "inherit", so a key issued with only a sustained rate
// keeps the service-wide burst. The bucket stays keyed by identity, so two keys with
// different limits never share one and a refusal here cannot spend another key's
// budget.
func (r *RateLimiter) AllowWith(_ context.Context, key string, rps float64, burst int) (bool, time.Duration) {
	if rps <= 0 {
		return r.allow(key, r.limit, r.burst)
	}
	if burst < 1 {
		burst = r.burst
	}
	return r.allow(key, rate.Limit(rps), burst)
}

// allow is the whole algorithm for one bucket shape.
func (r *RateLimiter) allow(key string, limit rate.Limit, burst int) (bool, time.Duration) {
	if r == nil || limit <= 0 {
		return true, 0
	}
	r.mu.Lock()
	b, ok := r.buckets[key]
	now := r.now()
	if !ok || b.limit != limit || b.burst != burst {
		b = &bucket{limiter: rate.NewLimiter(limit, burst), limit: limit, burst: burst}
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
