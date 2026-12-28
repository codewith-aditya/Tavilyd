package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/security"
	"github.com/astralabs/tavilyd/internal/usage"
)

type ctxKey int

const (
	ctxRequestID ctxKey = iota
	ctxAPIKey
	// ctxAPIKeyRateLimit carries the budget the key itself was issued with. It is set
	// by APIKeyContextMiddleware and read by RateLimitMiddleware, which run in that
	// order in the router chain, so the limiter never sees a credential the store has
	// not already verified.
	ctxAPIKeyRateLimit
)

// keyRateLimit is a per-key bucket as the request path needs it.
type keyRateLimit struct {
	rps   float64
	burst int
}

// RequestIDMiddleware assigns a request id, stores it in the context and echoes
// it back in X-Request-ID.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if id == "" || len(id) > 128 || !safeRequestID(id) {
			id = uuid.NewString()
		}
		ctx := context.WithValue(r.Context(), ctxRequestID, id)
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequestID extracts the request id from ctx.
func RequestID(ctx context.Context) string {
	if v, ok := ctx.Value(ctxRequestID).(string); ok {
		return v
	}
	return ""
}

// WithAPIKey stores the authenticated key identity for rate limiting.
func WithAPIKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, ctxAPIKey, key)
}

// APIKeyFromContext returns the key identity ("anonymous" when auth is off).
func APIKeyFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(ctxAPIKey).(string); ok && v != "" {
		return v
	}
	return "anonymous"
}

// withAPIKeyRateLimit records the override that came with the verified credential.
func withAPIKeyRateLimit(ctx context.Context, rps float64, burst int) context.Context {
	return context.WithValue(ctx, ctxAPIKeyRateLimit, keyRateLimit{rps: rps, burst: burst})
}

// apiKeyRateLimit returns the override for this request, and whether there is one.
// A record with rps 0 inherits the service-wide budget, so it reports false.
func apiKeyRateLimit(ctx context.Context) (keyRateLimit, bool) {
	v, ok := ctx.Value(ctxAPIKeyRateLimit).(keyRateLimit)
	return v, ok && v.rps > 0
}

// RecoverMiddleware converts panics into 500 responses instead of killing the
// process, and logs the stack-free panic value.
func RecoverMiddleware(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					// Without the stack a recovered panic is undebuggable.
					log.Error("panic recovered", "panic", rec, "path", r.URL.Path,
						"route", r.Pattern, "method", r.Method, "request_id", RequestID(r.Context()),
						"outcome", "panic", "stack", string(debug.Stack()))
					writeError(w, r, Errorf(http.StatusInternalServerError, "Internal server error"))
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// BodyLimitMiddleware caps request bodies; exceeding the cap yields 422.
func BodyLimitMiddleware(max int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, max)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// statusRecorder captures the status code and response size for logs/metrics.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += n
	return n, err
}

// Flush forwards flushes (needed if streaming is added later).
// Unwrap lets http.ResponseController reach the real writer. Without it the
// deadline control used by SSE handlers fails with ErrNotSupported, because every
// wrapper in the chain would hide it.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// AccessLogMiddleware logs one structured line per request and feeds metrics.
//
// routeOf resolves the matched pattern: the mux stores it on the request copy it
// hands to the handler, so reading r.Pattern here would print "unmatched" for
// every request and mislabel every metric series.
func AccessLogMiddleware(log *slog.Logger, m *observability.Metrics, routeOf func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			if m != nil {
				m.HTTPInflight.Inc()
				defer m.HTTPInflight.Dec()
			}
			rec := &statusRecorder{ResponseWriter: w}
			rctx := observability.WithLogger(r.Context(), log.With(
				"request_id", RequestID(r.Context()), "path", r.URL.Path, "method", r.Method,
			))
			next.ServeHTTP(rec, r.WithContext(rctx))
			dur := time.Since(start)
			if rec.status == 0 {
				rec.status = http.StatusOK
			}
			route := ""
			if routeOf != nil {
				route = routeOf(r)
			}
			if route == "" {
				route = "unmatched"
			}
			fields := []any{
				"request_id", RequestID(r.Context()), "route", route, "method", r.Method,
				"status", rec.status, "outcome", outcomeOf(rec.status),
				"bytes", rec.bytes, "duration_ms", dur.Milliseconds(),
			}
			if sid := strings.TrimSpace(r.Header.Get("X-Session-Id")); sid != "" {
				sum := sha256.Sum256([]byte(sid))
				fields = append(fields, "session", hex.EncodeToString(sum[:6]))
			}
			log.Info("http_request", fields...)
			if m != nil {
				m.ObserveRequest(route, r.Method, rec.status, dur)
			}
		})
	}
}

// RateLimitMiddleware applies the token bucket of the caller: the key's own bucket
// when the key was issued with a rate limit, the service-wide one otherwise.
func RateLimitMiddleware(limiter security.Limiter, m *observability.Metrics) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if limiter == nil || isHealthPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			budget, hasBudget := apiKeyRateLimit(r.Context())
			// A key with its own limit is still limited when the service-wide limiter is
			// switched off: that is exactly how a deployment sells limits to one
			// customer, and it is why the override is checked before Enabled().
			if !limiter.Enabled() && !hasBudget {
				next.ServeHTTP(w, r)
				return
			}
			var (
				ok    bool
				retry time.Duration
			)
			if over, canOverride := limiter.(security.BudgetedLimiter); canOverride && hasBudget {
				ok, retry = over.AllowWith(r.Context(), rateLimitKey(r), budget.rps, budget.burst)
			} else {
				ok, retry = limiter.Allow(r.Context(), rateLimitKey(r))
			}
			if ok {
				next.ServeHTTP(w, r)
				return
			}
			if m != nil {
				m.RateLimited.Inc()
				if hasBudget {
					m.PerKeyRateLimited.Inc()
				}
			}
			setRetryAfter(w, int64(retry.Seconds()))
			writeError(w, r, ErrRateLimited)
		})
	}
}

func isHealthPath(p string) bool {
	return p == "/health" || p == "/livez" || p == "/readyz"
}

// outcomeOf classifies a response for grepping. One request id plus an outcome
// label beats separate "success id"/"error id" values: the id is assigned before
// the outcome is known, and a caller can only ever quote the one id it got.
func outcomeOf(status int) string {
	switch {
	case status >= 500:
		return "server_error"
	case status >= 400:
		return "client_error"
	default:
		return "ok"
	}
}

// safeRequestID accepts only characters that survive a log shipper, a shell and
// a grep: the id arrives from the client and must not smuggle newlines or
// terminal escapes into the logs.
func safeRequestID(id string) bool {
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.', c == ':':
		default:
			return false
		}
	}
	return true
}

// rateLimitKey names the bucket. The credential is only used when
// APIKeyContextMiddleware already verified it: an unverified Authorization
// header is attacker-controlled, and naming buckets after it let a client mint
// unlimited quota and grow the bucket map without bound. Everything else shares
// one bucket per peer address.
func rateLimitKey(r *http.Request) string {
	if key := APIKeyFromContext(r.Context()); key != "" && key != "anonymous" {
		sum := sha256.Sum256([]byte(key))
		return "key:" + hex.EncodeToString(sum[:8])
	}
	return "ip:" + clientHost(r)
}

// clientHost is the peer address without the port. Forwarding headers are
// deliberately ignored: they are client-controlled unless a trusted proxy
// rewrites them, which this service does not assume.
func clientHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return strings.TrimSuffix(host, ".")
}

// bearerToken extracts "Authorization: Bearer <key>" or X-API-Key.
func bearerToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
			return strings.TrimSpace(h[7:])
		}
	}
	if k := strings.TrimSpace(r.Header.Get("X-API-Key")); k != "" {
		return k
	}
	return ""
}

// authenticate enforces the API key, accepting the legacy body api_key too.
//
// Two kinds of credential are valid: the bootstrap keys from API_KEY, so a
// deployment that predates the key store behaves exactly as before, and any live
// key issued through POST /keys. Bootstrap keys are compared first: that path is
// a few SHA-256 hashes in memory, while a managed key costs a snapshot lookup and
// occasionally a Redis read. Rejected credentials get the same answer either way,
// so a caller cannot tell whether a token was "almost" right.
func (s *Server) authenticate(r *http.Request, bodyKey string) error {
	if !s.auth.Enabled() && s.keyStore == nil {
		return nil
	}
	token := bearerToken(r)
	if token == "" {
		token = strings.TrimSpace(bodyKey)
	}
	if token == "" {
		return ErrUnauthorized
	}
	if s.auth.Enabled() && s.auth.Check(token) {
		return nil
	}
	if s.keyStore != nil && s.keyStore.Valid(r.Context(), token) {
		return nil
	}
	return ErrUnauthorized
}

// APIKeyContextMiddleware puts the validated key identity into the request
// context so usage counters never fall back to "anonymous".
//
// It also carries the key's own rate limit, which is a field of the record it just
// read: authenticating and then looking the record up again in the limiter would be
// two snapshot lookups per request for one answer.
func APIKeyContextMiddleware(auth *security.Authenticator, store *security.KeyStore) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A key store makes authentication mandatory even when API_KEY is
			// empty, because that is the whole point of managing keys: an
			// anonymous caller must not slip past the handlers that check.
			enforced := (auth != nil && auth.Enabled()) || store != nil
			key := ""
			var (
				limit    keyRateLimit
				hasLimit bool
			)
			switch {
			case !enforced:
				key = "anonymous"
			default:
				if token := bearerToken(r); token != "" {
					switch {
					case auth != nil && auth.Enabled() && auth.Check(token):
						key = token
					case store != nil:
						if rec, ok := store.Lookup(r.Context(), token); ok {
							key = token
							if rec.RateLimitRPS > 0 {
								limit, hasLimit = keyRateLimit{rps: rec.RateLimitRPS, burst: rec.RateLimitBurst}, true
							}
						}
					}
				}
			}
			ctx := r.Context()
			if key != "" {
				ctx = WithAPIKey(ctx, key)
			}
			if hasLimit {
				ctx = withAPIKeyRateLimit(ctx, limit.rps, limit.burst)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// UsageMiddleware counts authenticated requests and endpoint usage per key.
func UsageMiddleware(store UsageStore, enforced bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
			if store == nil || isHealthPath(r.URL.Path) || r.URL.Path == "/" || r.URL.Path == "/{$}" {
				return
			}
			key, hasKey := r.Context().Value(ctxAPIKey).(string)
			if !hasKey || key == "" {
				if enforced {
					return // invalid/missing key: not billable
				}
				key = "anonymous"
			}
			d := usage.Delta{Requests: 1}
			switch {
			case r.URL.Path == "/search" || r.URL.Path == "/exa/search":
				d.Searches = 1
			case r.URL.Path == "/extract" || r.URL.Path == "/exa/contents":
				d.Extracts = 1
			case r.URL.Path == "/crawl":
				d.Crawls = 1
			case r.URL.Path == "/map":
				d.Maps = 1
			case r.URL.Path == "/research" && r.Method == http.MethodPost:
				d.Research = 1
			}
			ctx, cancel := context.WithTimeout(r.Context(), 900*time.Millisecond)
			defer cancel()
			_ = store.Record(ctx, key, d)
		})
	}
}

// Chain applies middleware in the order given (outermost first).
func Chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}
