package api

// The per-key concurrency cap for /crawl and /map.
//
// These two endpoints are the only ones that fan out without an obvious bound: one
// crawl can walk hundreds of pages, spawn browser tabs and hold outbound sockets for
// the whole request budget. The rate limiter lets a caller start two of those a
// second for ever, and the extractor's fetch pool is created per call, so nothing in
// this process bounds how much work one credential can have running at once.
//
// This middleware is that bound. It wraps exactly these two routes inside the
// router, so no other endpoint pays for the bookkeeping. The rejection is a 429 with
// Retry-After rather than a queue: queueing moves the problem into a buffer that
// grows without limit, and a caller cannot tell a slow start from a stuck one.

import (
	"net/http"
	"strconv"
)

const (
	// concurrencyLimitHeader tells a rejected caller what the cap is, so an SDK can
	// size its own pool instead of guessing.
	concurrencyLimitHeader = "X-Concurrency-Limit"
	// concurrencyInUseHeader says how many were already running. Without it a 429
	// looks like a rate limit and the caller backs off at the wrong timescale.
	concurrencyInUseHeader = "X-Concurrency-In-Use"
)

// keyConcurrency wraps a handler with the per-caller cap.
//
// The identity is the one the rate limiter already uses: the verified key when
// authentication is on, the peer address when it is off. Reusing it matters,
// because it means a caller cannot escape the cap by dropping its Authorization
// header - it would simply move into the address bucket.
func (s *Server) keyConcurrency(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.concurrency == nil || !s.concurrency.Enabled() {
			next.ServeHTTP(w, r)
			return
		}
		release, inUse, ok := s.concurrency.TryAcquire(rateLimitKey(r))
		if !ok {
			if s.metrics != nil {
				s.metrics.ConcurrencyLimited.Inc()
			}
			w.Header().Set(concurrencyLimitHeader, strconv.Itoa(s.concurrency.Limit()))
			w.Header().Set(concurrencyInUseHeader, strconv.Itoa(inUse))
			// writeError sets Retry-After for a 429, and a caller that retries after
			// roughly that long will very likely find a free slot.
			writeError(w, r, ErrConcurrencyLimited)
			return
		}
		// Released however the handler ends: a completed crawl, a 400, a panic that
		// RecoverMiddleware turns into a 500, or a client that walked away.
		defer release()
		next.ServeHTTP(w, r)
	})
}
