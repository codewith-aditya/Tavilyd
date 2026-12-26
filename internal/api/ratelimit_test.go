package api

// The rate-limit middleware, tested against a stub limiter.
//
// That it *refuses* is covered end to end in hardening_test.go with the real local
// limiter. What is tested here is the seam: the middleware is written against the
// Limiter interface (so the shared Redis backend can be dropped in), it hands the
// limiter a live context, and it turns whatever retry hint it gets into a header
// without rounding it down to zero.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/security"
)

// stubLimiter records what it was asked and answers with fixed values.
type stubLimiter struct {
	enabled bool
	allow   bool
	retry   time.Duration

	mu    sync.Mutex
	calls []string
	ctxs  []context.Context
}

func (s *stubLimiter) Enabled() bool { return s.enabled }

func (s *stubLimiter) Allow(ctx context.Context, key string) (bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, key)
	s.ctxs = append(s.ctxs, ctx)
	if !s.enabled {
		return true, 0
	}
	return s.allow, s.retry
}

func (s *stubLimiter) lastKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) == 0 {
		return ""
	}
	return s.calls[len(s.calls)-1]
}

// serveLimited runs one request through the middleware and returns the recorder.
func serveLimited(t *testing.T, limiter security.Limiter, token string) *httptest.ResponseRecorder {
	t.Helper()
	handler := RateLimitMiddleware(limiter, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Context() == nil {
			t.Error("the handler received a nil context")
		}
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/search", nil)
	if token != "" {
		req = req.WithContext(WithAPIKey(req.Context(), token))
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestRateLimitMiddlewareUsesRetryHint(t *testing.T) {
	limiter := &stubLimiter{enabled: true, allow: false, retry: 2500 * time.Millisecond}
	rec := serveLimited(t, limiter, "key-a")

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	// 2.5s must become "2", not "0" and not "3": the header is whole seconds and a
	// zero invites a retry that is certain to be refused again.
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q, want 2", got)
	}
	if body := rec.Body.String(); !strings.Contains(body, "Rate limit exceeded") {
		t.Fatalf("body = %s, want the standard rate-limit error", body)
	}
	// The limiter is keyed by a namespaced hash of the verified credential, never by
	// the credential itself.
	key := limiter.lastKey()
	if key == "key-a" || !strings.HasPrefix(key, "key:") || len(key) < len("key:")+8 {
		t.Fatalf("limiter key = %q, want a hashed, namespaced identity", key)
	}
}

func TestRateLimitMiddlewareForwardsLiveContext(t *testing.T) {
	limiter := &stubLimiter{enabled: true, allow: true}
	rec := serveLimited(t, limiter, "key-b")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if len(limiter.ctxs) != 1 {
		t.Fatalf("limiter was called %d times, want 1", len(limiter.ctxs))
	}
	if limiter.ctxs[0] == nil {
		t.Fatal("the limiter received a nil context: the shared backend needs it for Eval")
	}
	if err := limiter.ctxs[0].Err(); err != nil {
		t.Fatalf("the limiter received an already-cancelled context: %v", err)
	}
}

// A limiter that reports itself disabled must not be consulted for a decision, and
// must not stop the request.
func TestRateLimitMiddlewareDisabledLimiter(t *testing.T) {
	limiter := &stubLimiter{enabled: false}
	if rec := serveLimited(t, limiter, ""); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if key := limiter.lastKey(); key != "" {
		t.Fatalf("a disabled limiter was still asked about %q", key)
	}
}

// A nil limiter is the "no bucket at all" configuration; it must mean unlimited
// rather than a panic.
func TestRateLimitMiddlewareNilLimiter(t *testing.T) {
	rec := serveLimited(t, nil, "key-c")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

// setRetryAfter is the other half of the hint: an unset or sub-second Retry-After
// must still say one second.
func TestSetRetryAfterNeverZero(t *testing.T) {
	for _, tc := range []struct {
		in   int64
		want string
	}{
		{0, "1"},
		{-3, "1"},
		{1, "1"},
		{7, "7"},
	} {
		rec := httptest.NewRecorder()
		setRetryAfter(rec, tc.in)
		if got := rec.Header().Get("Retry-After"); got != tc.want {
			t.Fatalf("setRetryAfter(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
