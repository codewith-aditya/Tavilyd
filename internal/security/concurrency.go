package security

// Per-caller concurrency caps.
//
// Rate limiting answers "how many requests per second" and says nothing about how
// many are *running*. Two crawls a second is a polite rate and still a dozen crawls
// in flight, each of them fetching dozens of pages: browser tabs, outbound sockets
// and bandwidth are handed to whoever asks loudest. The failure is not an error any
// one caller sees - it is everyone else's latency.
//
// This file is the smallest thing that fixes that: a counter per caller, a cap, and
// a non-blocking acquire. Non-blocking on purpose. Queueing the excess would move
// the problem (the queue becomes the new unbounded resource) and a caller cannot
// tell a slow start from a stuck one. A 429 with a Retry-After says "you already
// have your share running; come back when one finishes", which is actionable.
//
// Scope: the counter lives in this process. Two replicas each allow `limit`, so the
// effective cap is limit x replicas until the limiter moves to Redis; that is stated
// in the docs rather than papered over.

import "sync"

// Concurrency caps how many operations one caller may have running at once.
//
// It is safe for concurrent use and safe on a nil receiver, so the callers that sit
// on the request path do not need a nil check per call.
type Concurrency struct {
	limit int

	mu    sync.Mutex
	inUse map[string]int
}

// NewConcurrency builds a tracker. A limit of zero or less disables it: every
// acquire succeeds and nothing is counted, which is the behaviour a deployment
// wants when it has one trusted client and no need for the bookkeeping.
func NewConcurrency(limit int) *Concurrency {
	if limit < 0 {
		limit = 0
	}
	return &Concurrency{limit: limit, inUse: make(map[string]int)}
}

// Enabled reports whether a cap is configured.
func (c *Concurrency) Enabled() bool { return c != nil && c.limit > 0 }

// Limit returns the configured cap, 0 when disabled.
func (c *Concurrency) Limit() int {
	if c == nil {
		return 0
	}
	return c.limit
}

// TryAcquire reserves one slot for key.
//
// It returns a release function that must be called when the work finishes, the
// number of slots in use for that key *after* the reservation, and whether the
// reservation happened. The release function is idempotent: a handler that defers
// it and also calls it on an early error must not make the counter go negative,
// because a negative counter would silently hand the caller an extra slot forever.
func (c *Concurrency) TryAcquire(key string) (release func(), inUse int, ok bool) {
	if c == nil || c.limit <= 0 {
		// Disabled: hand back a no-op release so callers need one code path.
		return func() {}, 0, true
	}
	if key == "" {
		// An empty identity would make every anonymous caller share one bucket; the
		// HTTP layer never passes one, and naming it keeps the map readable.
		key = "anonymous"
	}

	c.mu.Lock()
	n := c.inUse[key]
	if n >= c.limit {
		c.mu.Unlock()
		return func() {}, n, false
	}
	c.inUse[key] = n + 1
	c.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() { c.release(key) })
	}, n + 1, true
}

// release returns one slot and forgets the key when nothing is running.
//
// Deleting at zero is what keeps the map proportional to *active* callers instead of
// every caller that ever made a request: an unbounded map keyed by credential is a
// slow memory leak that only shows up after a few weeks in production.
func (c *Concurrency) release(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.inUse[key]
	if n <= 1 {
		delete(c.inUse, key)
		return
	}
	c.inUse[key] = n - 1
}

// InUse reports how many operations are running for key right now.
func (c *Concurrency) InUse(key string) int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inUse[key]
}

// Active reports how many distinct callers have work in flight. It exists for
// tests and for a future gauge; it is deliberately O(callers) and must not be used
// on the request path.
func (c *Concurrency) Active() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.inUse)
}
