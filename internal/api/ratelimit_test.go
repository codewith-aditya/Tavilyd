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
	"fmt"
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

// budgetStub is a Limiter that also accepts a per-key budget, so the middleware's
// hand-off can be asserted without a real bucket in the way.
type budgetStub struct {
	stubLimiter
	mu       sync.Mutex
	override []string
}

func (b *budgetStub) AllowWith(ctx context.Context, key string, rps float64, burst int) (bool, time.Duration) {
	b.mu.Lock()
	b.override = append(b.override, fmt.Sprintf("%s:%g:%d", key, rps, burst))
	b.mu.Unlock()
	// Its own verdict rather than stubLimiter.Allow, which answers "allowed" while the
	// limiter is disabled: a per-key budget is enforced precisely in that state.
	return b.allow, 0
}

func (b *budgetStub) lastOverride() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.override) == 0 {
		return ""
	}
	return b.override[len(b.override)-1]
}

// serveLimitedWithBudget runs one request whose verified credential came with a
// per-key rate limit, the way APIKeyContextMiddleware sets it up.
func serveLimitedWithBudget(t *testing.T, limiter security.Limiter, rps float64, burst int) *httptest.ResponseRecorder {
	t.Helper()
	handler := RateLimitMiddleware(limiter, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/search", nil)
	ctx := WithAPIKey(req.Context(), "key-budget")
	req = req.WithContext(withAPIKeyRateLimit(ctx, rps, burst))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// TestRateLimitMiddlewareUsesTheKeyBudget is the integration decision: the override
// travels in the request context, a limiter that understands it is asked with the key's
// numbers, and one that does not keeps working - that deployment simply enforces the
// service-wide budget for every key, which is what it did before this feature.
func TestRateLimitMiddlewareUsesTheKeyBudget(t *testing.T) {
	cases := []struct {
		name string
		// limiter is built by the case, because two of them are different types.
		budgeted bool
		enabled  bool
		allow    bool
		rps      float64
		burst    int
		wantCode int
		// wantOverride is the AllowWith argument the middleware had to use.
		wantOverride string
	}{
		{
			name: "override reaches the budgeted limiter", budgeted: true, enabled: true, allow: true,
			rps: 2, burst: 2, wantCode: http.StatusOK, wantOverride: ":2:2",
		},
		{
			name: "a refused override is a 429", budgeted: true, enabled: true, allow: false,
			rps: 2, burst: 2, wantCode: http.StatusTooManyRequests, wantOverride: ":2:2",
		},
		{
			// RATE_LIMIT_RPS=0 with a key that has its own limit: the override is the
			// only reason this request is limited at all.
			name: "override applies while the service limiter is off", budgeted: true, enabled: false, allow: false,
			rps: 5, burst: 1, wantCode: http.StatusTooManyRequests, wantOverride: ":5:1",
		},
		{
			name: "a limiter without budget support still limits", budgeted: false, enabled: true, allow: false,
			rps: 2, burst: 2, wantCode: http.StatusTooManyRequests,
		},
		{
			name: "a limiter without budget support and no service budget allows", budgeted: false, enabled: false, allow: false,
			rps: 2, burst: 2, wantCode: http.StatusOK,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var limiter security.Limiter = &stubLimiter{enabled: tc.enabled, allow: tc.allow}
			stub := &budgetStub{stubLimiter: stubLimiter{enabled: tc.enabled, allow: tc.allow}}
			if tc.budgeted {
				limiter = stub
			}
			rec := serveLimitedWithBudget(t, limiter, tc.rps, tc.burst)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantOverride == "" {
				return
			}
			got := stub.lastOverride()
			if !strings.HasSuffix(got, tc.wantOverride) {
				t.Fatalf("AllowWith was called with %q, want the key's own %q suffix", got, tc.wantOverride)
			}
		})
	}
}
