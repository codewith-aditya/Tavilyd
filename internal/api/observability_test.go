package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/astralabs/tavilyd/internal/observability"
)

// recordSink keeps every log record, including attrs bound with With(), so the
// tests see exactly what a log shipper would see.
type recordSink struct {
	mu      sync.Mutex
	records []map[string]any
}

type recordHandler struct {
	sink  *recordSink
	bound []slog.Attr
}

func newRecorder() *recordHandler { return &recordHandler{sink: &recordSink{}} }

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordHandler) Handle(_ context.Context, rec slog.Record) error {
	m := map[string]any{"level": rec.Level.String(), "msg": rec.Message}
	for _, a := range h.bound {
		m[a.Key] = a.Value.Any()
	}
	rec.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.Any()
		return true
	})
	h.sink.mu.Lock()
	h.sink.records = append(h.sink.records, m)
	h.sink.mu.Unlock()
	return nil
}

func (h *recordHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	bound := make([]slog.Attr, 0, len(h.bound)+len(attrs))
	bound = append(bound, h.bound...)
	bound = append(bound, attrs...)
	return &recordHandler{sink: h.sink, bound: bound}
}

func (h *recordHandler) WithGroup(string) slog.Handler { return h }

func (h *recordHandler) last() map[string]any {
	h.sink.mu.Lock()
	defer h.sink.mu.Unlock()
	if len(h.sink.records) == 0 {
		return nil
	}
	return h.sink.records[len(h.sink.records)-1]
}

func (h *recordHandler) byMsg(msg string) map[string]any {
	h.sink.mu.Lock()
	defer h.sink.mu.Unlock()
	for i := len(h.sink.records) - 1; i >= 0; i-- {
		if h.sink.records[i]["msg"] == msg {
			return h.sink.records[i]
		}
	}
	return nil
}

// loggedRequest builds a request whose context already carries both the request
// id and the request-scoped logger, the way the middleware chain leaves it.
func loggedRequest(t *testing.T, h *recordHandler, requestID string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/search", nil)
	log := slog.New(h)
	ctx := observability.WithLogger(req.Context(), log.With("request_id", requestID, "path", "/search", "method", "POST"))
	ctx = context.WithValue(ctx, ctxRequestID, requestID)
	return req.WithContext(ctx)
}

// A customer report of "request <id> gave 500" must be findable in the body too.
func TestErrorBodyCarriesRequestID(t *testing.T) {
	h := newRecorder()
	req := loggedRequest(t, h, "req-abc-123")
	rec := httptest.NewRecorder()
	writeError(rec, req, Errorf(http.StatusBadGateway, "Upstream search service unavailable"))

	var body struct {
		Detail struct {
			Error     string `json:"error"`
			RequestID string `json:"request_id"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if body.Detail.RequestID != "req-abc-123" {
		t.Fatalf("error body request_id = %q, want req-abc-123", body.Detail.RequestID)
	}
	if body.Detail.Error != "Upstream search service unavailable" {
		t.Fatalf("error message changed: %q", body.Detail.Error)
	}
}

func TestFailureLoggingLevelsAndFields(t *testing.T) {
	cases := []struct {
		status int
		level  string
		msg    string
	}{
		{http.StatusInternalServerError, "ERROR", "request failed"},
		{http.StatusBadRequest, "INFO", "request failed"},
		{http.StatusUnauthorized, "DEBUG", "request rejected"},
		{http.StatusNotFound, "DEBUG", "request rejected"},
		{http.StatusTooManyRequests, "DEBUG", "request rejected"},
	}
	for _, tc := range cases {
		h := newRecorder()
		req := loggedRequest(t, h, "rid-"+tc.msg)
		req.Pattern = "POST /search"
		writeError(httptest.NewRecorder(), req, Errorf(tc.status, "boom"))
		line := h.last()
		if line == nil {
			t.Fatalf("%d: nothing logged", tc.status)
		}
		if line["level"] != tc.level || line["msg"] != tc.msg {
			t.Fatalf("%d: level/msg = %v/%v, want %v/%v", tc.status, line["level"], line["msg"], tc.level, tc.msg)
		}
		for _, key := range []string{"request_id", "route", "status", "outcome", "message"} {
			if _, ok := line[key]; !ok {
				t.Fatalf("%d: log line is missing %q: %v", tc.status, key, line)
			}
		}
		if line["request_id"] != "rid-"+tc.msg {
			t.Fatalf("%d: request_id = %v", tc.status, line["request_id"])
		}
	}
}

type wrappedError struct {
	msg string
	err error
}

func (e *wrappedError) Error() string { return e.msg + ": " + e.err.Error() }
func (e *wrappedError) Unwrap() error { return e.err }

// The wrapped cause is what actually explains an upstream failure.
func TestFailureLogCarriesWrappedCause(t *testing.T) {
	h := newRecorder()
	req := loggedRequest(t, h, "rid-cause")
	cause := Errorf(http.StatusBadGateway, "searxng returned 502")
	writeError(httptest.NewRecorder(), req, &wrappedError{msg: "search: upstream failed", err: cause})
	if line := h.last(); line["cause"] == nil {
		t.Fatalf("cause not logged: %v", line)
	}
}

func TestPanicLogCarriesStackAndRequestID(t *testing.T) {
	h := newRecorder()
	handler := RecoverMiddleware(slog.New(h))(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))
	req := httptest.NewRequest(http.MethodGet, "/search", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxRequestID, "rid-panic"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	line := h.byMsg("panic recovered")
	if line == nil {
		t.Fatal("panic was not logged")
	}
	if line["request_id"] != "rid-panic" {
		t.Fatalf("request_id = %v", line["request_id"])
	}
	stack, _ := line["stack"].(string)
	if !strings.Contains(stack, "goroutine") || !strings.Contains(stack, "panic") {
		t.Fatalf("stack trace missing: %q", stack)
	}
	if line["outcome"] != "panic" {
		t.Fatalf("outcome = %v, want panic", line["outcome"])
	}
}

// An id from the client must not be able to smuggle control characters into the
// logs or the response headers.
func TestInboundRequestIDIsSanitised(t *testing.T) {
	handler := RequestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if RequestID(r.Context()) == "" {
			t.Error("handler saw an empty request id")
		}
	}))
	for _, hostile := range []string{"id with space", "line\nbreak", "esc\x1b[31m", strings.Repeat("a", 200)} {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.Header.Set("X-Request-ID", hostile)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		got := rec.Header().Get("X-Request-ID")
		if got == hostile {
			t.Fatalf("hostile id %q was echoed back verbatim", hostile)
		}
		if !safeRequestID(got) {
			t.Fatalf("issued id %q is not safe", got)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("X-Request-ID", "trace-42.abc_DEF")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Request-ID"); got != "trace-42.abc_DEF" {
		t.Fatalf("valid id was replaced: %q", got)
	}
}

// The access log is what an operator greps first: it must carry the id, the
// route that actually matched and the outcome.
func TestAccessLogLineIsTraceable(t *testing.T) {
	h := newRecorder()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /search", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	routeOf := func(r *http.Request) string {
		if p := r.Pattern; p != "" {
			return p
		}
		_, p := mux.Handler(r)
		return p
	}
	handler := Chain(mux, RequestIDMiddleware, AccessLogMiddleware(slog.New(h), nil, routeOf))
	req := httptest.NewRequest(http.MethodPost, "/search", nil)
	req.Header.Set("X-Request-ID", "trace-access-1")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	line := h.byMsg("http_request")
	if line == nil {
		t.Fatal("access log line missing")
	}
	for _, key := range []string{"request_id", "route", "method", "status", "outcome", "bytes", "duration_ms"} {
		if _, ok := line[key]; !ok {
			t.Fatalf("access log is missing %q: %v", key, line)
		}
	}
	if line["request_id"] != "trace-access-1" {
		t.Fatalf("request_id = %v", line["request_id"])
	}
	if line["route"] != "POST /search" {
		t.Fatalf("route = %v (the mux pattern must be recorded)", line["route"])
	}
	if line["status"] != int64(http.StatusTeapot) {
		t.Fatalf("status = %v", line["status"])
	}
	if line["outcome"] != "client_error" {
		t.Fatalf("outcome = %v", line["outcome"])
	}
}

func TestOutcomeClassifier(t *testing.T) {
	cases := map[int]string{
		http.StatusOK:                  "ok",
		http.StatusAccepted:            "ok",
		http.StatusBadRequest:          "client_error",
		http.StatusUnauthorized:        "client_error",
		http.StatusTooManyRequests:     "client_error",
		http.StatusInternalServerError: "server_error",
		http.StatusBadGateway:          "server_error",
		http.StatusGatewayTimeout:      "server_error",
	}
	for status, want := range cases {
		if got := outcomeOf(status); got != want {
			t.Fatalf("%d: outcome = %q, want %q", status, got, want)
		}
	}
}
