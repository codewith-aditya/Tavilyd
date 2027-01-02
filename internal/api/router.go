package api

import "net/http"

// Router wires the public endpoints and the middleware chain.
func (s *Server) Router() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /search", s.HandleSearch)
	// /news is the /search handler with the news intent: the same body, cache,
	// accounting and response type, so it is mounted as a sibling rather than
	// behind a second pipeline. See handleSearch and searchIntent.
	mux.HandleFunc("POST /news", s.HandleNews)
	// /images is its own handler rather than an intent: it changes the response
	// object (per-query statuses), the work (one SearXNG request per query, no
	// extraction or reranking) and the limits, so sharing /search's pipeline would
	// mean sharing none of it.
	mux.HandleFunc("POST /images", s.HandleImages)
	mux.HandleFunc("POST /extract", s.HandleExtract)
	mux.HandleFunc("POST /screenshot", s.HandleScreenshot)
	mux.HandleFunc("POST /exa/search", s.HandleExaSearch)
	mux.HandleFunc("POST /exa/contents", s.HandleExaContents)
	mux.HandleFunc("POST /exa/findSimilar", s.HandleExaFindSimilar)
	mux.HandleFunc("GET /health", s.HandleHealth)
	mux.HandleFunc("GET /livez", s.HandleLivez)
	mux.HandleFunc("GET /readyz", s.HandleReadyz)
	// The two fan-out endpoints carry the per-caller concurrency cap. Mounting them
	// through the wrapper instead of inside the global chain keeps the accounting to
	// the routes that can actually exhaust the fetch pool.
	mux.Handle("POST /map", s.keyConcurrency(http.HandlerFunc(s.HandleMap)))
	mux.HandleFunc("POST /feedback", s.HandleFeedback)
	mux.HandleFunc("GET /usage", s.HandleUsage)
	mux.Handle("POST /crawl", s.keyConcurrency(http.HandlerFunc(s.HandleCrawl)))
	mux.HandleFunc("POST /research", s.HandleResearchCreate)
	mux.HandleFunc("GET /research/{request_id}", s.HandleResearchGet)
	// A snapshot UID names one captured search; this reads its provenance. Mounted
	// unconditionally like the research read: without a cache it answers 404, which
	// is true - nothing was ever captured - and it tells a scanner nothing extra.
	mux.HandleFunc("GET /snapshots/{uid}", s.HandleSnapshotGet)

	// Local mini-index. Reads are mounted whenever the index exists; the two
	// writing routes need ADMIN_KEY, so without it they are absent rather than
	// present and unauthorisable - the same choice /keys makes.
	if s.indexer != nil {
		mux.HandleFunc("GET /index/stats", s.HandleIndexStats)
		if s.adminSurfaceEnabled() {
			mux.HandleFunc("POST /index", s.HandleIndex)
			mux.HandleFunc("DELETE /index", s.HandleIndexDelete)
		}
	}

	// Administrative key management. The routes are mounted only when the
	// operator configured ADMIN_KEY, so an unconfigured deployment answers 404
	// ("this route does not exist") instead of 401 ("you guessed a route that
	// exists and needs a password"), which tells a scanner nothing.
	if s.keysEnabled() {
		mux.HandleFunc("POST /keys", s.HandleCreateKey)
		mux.HandleFunc("GET /keys", s.HandleListKeys)
		mux.HandleFunc("DELETE /keys/{id}", s.HandleRevokeKey)
	}
	mux.HandleFunc("GET /{$}", s.HandleRoot)
	mux.HandleFunc("/", s.HandleNotFound)

	idem := newIdempotencyMiddleware(s.cache, s.cfg.IdempotencyTTL, 0, s.log)

	// Order matters: the request-scoped logger is installed before the panic
	// handler so a recovered panic logs with its request id, and the key context
	// is installed before the limiter so it can bucket on a verified credential.
	return Chain(mux,
		RequestIDMiddleware,
		AccessLogMiddleware(s.log, s.metrics, func(r *http.Request) string {
			if p := r.Pattern; p != "" {
				return p
			}
			_, p := mux.Handler(r)
			return p
		}),
		RecoverMiddleware(s.log),
		APIKeyContextMiddleware(s.auth, s.keyStore),
		// Usage is only billed for a verified credential. With the key store
		// enabled that is true even when API_KEY is empty, so the "enforced"
		// flag has to consider both authenticators.
		UsageMiddleware(s.usage, s.auth.Enabled() || s.keyStore != nil),
		BodyLimitMiddleware(s.cfg.MaxBodyBytes),
		RateLimitMiddleware(s.limiter, s.metrics),
		// Innermost: a replayed request must not create a second job or charge a
		// second credit, so the handler is the first thing it skips.
		idem.Middleware,
	)
}
