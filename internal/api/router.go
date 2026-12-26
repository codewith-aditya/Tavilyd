package api

import "net/http"

// Router wires the public endpoints and the middleware chain.
func (s *Server) Router() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /search", s.HandleSearch)
	mux.HandleFunc("POST /extract", s.HandleExtract)
	mux.HandleFunc("POST /exa/search", s.HandleExaSearch)
	mux.HandleFunc("POST /exa/contents", s.HandleExaContents)
	mux.HandleFunc("GET /health", s.HandleHealth)
	mux.HandleFunc("GET /livez", s.HandleLivez)
	mux.HandleFunc("GET /readyz", s.HandleReadyz)
	mux.HandleFunc("POST /map", s.HandleMap)
	mux.HandleFunc("POST /feedback", s.HandleFeedback)
	mux.HandleFunc("GET /usage", s.HandleUsage)
	mux.HandleFunc("POST /crawl", s.HandleCrawl)
	mux.HandleFunc("POST /research", s.HandleResearchCreate)
	mux.HandleFunc("GET /research/{request_id}", s.HandleResearchGet)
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
		APIKeyContextMiddleware(s.auth),
		UsageMiddleware(s.usage, s.auth),
		BodyLimitMiddleware(s.cfg.MaxBodyBytes),
		RateLimitMiddleware(s.limiter, s.metrics),
		// Innermost: a replayed request must not create a second job or charge a
		// second credit, so the handler is the first thing it skips.
		idem.Middleware,
	)
}
