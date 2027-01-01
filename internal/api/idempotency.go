// Idempotency-Key support.
//
// Agents retry. A dropped connection, a timeout, an SDK-level retry: the client
// sends the same request again and has no way to know whether the first attempt
// was billed. For a metered API that is the difference between a correct invoice
// and a customer complaining that they were charged twice.
//
// The contract implemented here follows the widely used Stripe/IETF shape:
//
//   - a client may send `Idempotency-Key: <opaque string>` on a POST request;
//   - the first request executes and its response is stored for the configured
//     TTL;
//   - any later request with the same key (and the same caller) is answered from
//     that stored response and never reaches the handler again, so no second job
//     is created and no second credit is charged;
//   - a failed request (5xx) is *not* stored: a retry after a transient failure
//     must be allowed to succeed;
//   - streaming responses are never replayed, because a replayed event stream is
//     useless to the client — the retry executes normally instead.
//
// Keys are scoped to the caller: two customers that happen to pick the same
// string never see each other's response.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// idempotencyHeader is the request header a client sets to make a retry safe.
	idempotencyHeader = "Idempotency-Key"
	// idempotencyReplayHeader tells a caller that the response came from the
	// store instead of from a fresh execution. Useful in support tickets.
	idempotencyReplayHeader = "X-Idempotent-Replay"
	// idempotencyKeyMin/KeyMax bound the accepted key length.
	idempotencyKeyMin = 8
	idempotencyKeyMax = 128
)

// replayableHeaders are the response headers worth replaying. Everything else is
// either per-connection or produced by the middleware that wraps this one (the
// request id, for instance, must stay unique per request, not per execution).
var replayableHeaders = []string{
	"Content-Type",
	"X-Timing",
	"X-Partial-Results",
	"X-Answer-Status",
	"X-Credits-Limit",
	"X-Credits-Used",
	"X-Credits-Remaining",
	// A retry carries the same session_id as the request it repeats, so replaying
	// the echo keeps a replayed response honest about the run it belongs to.
	"X-Session-Id",
}

// isAdminSurfacePath reports whether p belongs to the administrative API, whose
// responses carry secrets and must never be stored or replayed.
func isAdminSurfacePath(p string) bool {
	return p == "/keys" || strings.HasPrefix(p, "/keys/")
}

// idempotencyStore is the subset of the cache used here. *cache.Cache satisfies
// it; tests use an in-memory map so they do not need Redis.
type idempotencyStore interface {
	Get(ctx context.Context, key string) ([]byte, bool)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration)
}

// idempotentResponse is what gets stored: the status, the headers we replay and
// the body verbatim.
//
// Replayable is stored too, because a waiter that races the leader needs to know
// whether it may answer from the store or has to execute the handler itself
// (which is the case for event streams and for responses too large to keep).
type idempotentResponse struct {
	Status     int               `json:"status"`
	Header     map[string]string `json:"header,omitempty"`
	Body       string            `json:"body,omitempty"`
	Replayable bool              `json:"replayable"`
}

// idempotencyMiddleware executes a POST at most once per (caller, key).
type idempotencyMiddleware struct {
	store   idempotencyStore
	ttl     time.Duration
	maxBody int
	log     *slog.Logger
	// group serialises concurrent requests that carry the same key inside this
	// process, so two racing retries cannot both reach the handler.
	group singleflight.Group
}

func newIdempotencyMiddleware(store idempotencyStore, ttl time.Duration, maxBody int, log *slog.Logger) *idempotencyMiddleware {
	if maxBody <= 0 {
		maxBody = 4 << 20
	}
	return &idempotencyMiddleware{store: store, ttl: ttl, maxBody: maxBody, log: log}
}

// Middleware wraps next. It is a no-op when the feature is disabled (ttl <= 0),
// when there is no store, or when the request is not a keyed POST.
func (m *idempotencyMiddleware) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m == nil || m.store == nil || m.ttl <= 0 || r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		// Administrative responses are never replayed. POST /keys answers with a
		// plaintext secret and authorises inside the handler, which a replay skips
		// by design: storing that 201 would put a usable key in Redis for the whole
		// IDEMPOTENCY_TTL and hand it to any caller who guessed the idempotency key.
		if isAdminSurfacePath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		rawKey := strings.TrimSpace(r.Header.Get(idempotencyHeader))
		if rawKey == "" {
			next.ServeHTTP(w, r)
			return
		}
		if !validIdempotencyKey(rawKey) {
			// A malformed key must not silently disable the guarantee the caller
			// believes it has: tell them, then process the request normally.
			w.Header().Set(idempotencyReplayHeader, "ignored-invalid-key")
			if m.log != nil {
				m.log.Debug("idempotency key ignored", "reason", "invalid", "request_id", RequestID(r.Context()))
			}
			next.ServeHTTP(w, r)
			return
		}

		storeKey := idempotencyStoreKey(r, rawKey)

		// Fast path: a completed execution is already on file.
		if env, ok := m.load(r.Context(), storeKey); ok {
			m.replay(w, env)
			return
		}

		var executed bool
		result := m.group.DoChan(storeKey, func() (any, error) {
			// Another instance (or a request that finished while we waited) may
			// have stored the response in the meantime.
			if env, ok := m.load(context.WithoutCancel(r.Context()), storeKey); ok {
				return env, nil
			}
			executed = true
			rec := &recordingWriter{ResponseWriter: w, maxBody: m.maxBody}
			next.ServeHTTP(rec, r)
			env := rec.envelope()
			if env.Replayable {
				raw, err := json.Marshal(env)
				if err == nil {
					// Store with a detached context: the caller's context may be
					// canceled the moment the response has been written, and a
					// retry must still find the record.
					m.store.Set(context.WithoutCancel(r.Context()), storeKey, raw, m.ttl)
				}
			}
			return env, nil
		})

		select {
		case <-r.Context().Done():
			// The client is gone; the leader keeps running and will store the
			// result for the retry that prompted this whole feature.
			return
		case res := <-result:
			env, _ := res.Val.(*idempotentResponse)
			if executed {
				// This goroutine already streamed the real response.
				return
			}
			if env == nil || !env.Replayable {
				// Nothing safe to replay (stream, oversized body or failure):
				// let this request do its own work.
				next.ServeHTTP(w, r)
				return
			}
			m.replay(w, env)
		}
	})
}

// load decodes a stored response, treating a corrupt entry as a miss.
func (m *idempotencyMiddleware) load(ctx context.Context, key string) (*idempotentResponse, bool) {
	raw, ok := m.store.Get(ctx, key)
	if !ok || len(raw) == 0 {
		return nil, false
	}
	var env idempotentResponse
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, false
	}
	return &env, true
}

// replay writes a stored response without touching the handler.
func (m *idempotencyMiddleware) replay(w http.ResponseWriter, env *idempotentResponse) {
	for name, value := range env.Header {
		w.Header().Set(name, value)
	}
	w.Header().Set(idempotencyReplayHeader, "true")
	if env.Status == 0 {
		env.Status = http.StatusOK
	}
	w.WriteHeader(env.Status)
	if env.Body != "" {
		_, _ = w.Write([]byte(env.Body))
	}
}

// idempotencyStoreKey scopes the caller's key. The caller identity is the same
// value the usage counters use; when authentication is off every caller is
// "anonymous", so the peer address is mixed in to keep tenants apart.
func idempotencyStoreKey(r *http.Request, rawKey string) string {
	scope := APIKeyFromContext(r.Context())
	if scope == "" || scope == "anonymous" {
		scope = "anonymous@" + clientHost(r)
	}
	sum := sha256.Sum256([]byte(scope + "\x00" + rawKey))
	return "idem:v1:" + hex.EncodeToString(sum[:])
}

// validIdempotencyKey accepts the same conservative character set as request
// ids: a key ends up in a Redis key and in log lines, so control characters and
// whitespace are refused rather than escaped.
func validIdempotencyKey(key string) bool {
	if len(key) < idempotencyKeyMin || len(key) > idempotencyKeyMax {
		return false
	}
	return safeRequestID(key)
}

// recordingWriter tees the handler's response to the client while keeping a
// bounded copy for the idempotency store.
//
// The copy is dropped as soon as it would exceed maxBody, or when the handler
// switches to an event stream: neither can be replayed faithfully.
type recordingWriter struct {
	http.ResponseWriter
	status    int
	buf       bytes.Buffer
	maxBody   int
	overflow  bool
	streaming bool
}

func (w *recordingWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
		if strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
			w.streaming = true
			w.overflow = true
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *recordingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if !w.overflow {
		if w.buf.Len()+len(b) > w.maxBody {
			w.overflow = true
			w.buf.Reset()
		} else {
			w.buf.Write(b)
		}
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the real writer (write deadlines).
func (w *recordingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush keeps streaming handlers working through the wrapper.
func (w *recordingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// envelope turns the recorded response into the stored shape.
func (w *recordingWriter) envelope() *idempotentResponse {
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	env := &idempotentResponse{Status: status}
	// Only a completed, non-streamed, fully buffered 2xx/4xx response is worth
	// replaying. A 5xx means "try again", so it must not be pinned.
	env.Replayable = !w.streaming && !w.overflow && status < http.StatusInternalServerError
	if !env.Replayable {
		return env
	}
	env.Body = w.buf.String()
	header := make(map[string]string, len(replayableHeaders))
	for _, name := range replayableHeaders {
		if value := w.Header().Get(name); value != "" {
			header[name] = value
		}
	}
	if len(header) > 0 {
		env.Header = header
	}
	return env
}
