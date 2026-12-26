package api

// Tests for the per-key concurrency cap on /crawl and /map.
//
// The middleware is exercised two ways: directly, around a handler that blocks on a
// channel (which is the only way to make "two in flight at once" deterministic), and
// through the real router, because what matters most is *where* the wrapper is
// mounted - a cap on the wrong route is worse than no cap, it refuses work that was
// never a problem.

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/security"
)

// blockingHandler stays inside ServeHTTP until the test releases it, and reports
// how many requests reached it concurrently.
type blockingHandler struct {
	started chan struct{}
	release chan struct{}
}

func newBlockingHandler() *blockingHandler {
	return &blockingHandler{started: make(chan struct{}, 8), release: make(chan struct{})}
}

func (h *blockingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.started <- struct{}{}
	select {
	case <-h.release:
	case <-r.Context().Done():
	}
	w.WriteHeader(http.StatusOK)
}

// serve runs one request through h and returns the recorder. It is synchronous, so
// every caller that needs two requests in flight must run it in a goroutine.
func serve(t *testing.T, h http.Handler, token, remote string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/crawl", nil)
	req.RemoteAddr = remote
	if token != "" {
		req = req.WithContext(WithAPIKey(req.Context(), token))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// concurrencyServer builds the smallest Server that can serve the middleware.
func concurrencyServer(limit int) *Server {
	return &Server{
		cfg:         &config.Config{},
		log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		concurrency: security.NewConcurrency(limit),
	}
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body is not the standard envelope: %v\n%s", err, rec.Body.String())
	}
	return body.Detail.Error
}

// The core contract: one slot, a second request refused with headers that explain
// why, and a different key unaffected.
func TestKeyConcurrencyRefusesSecondRequest(t *testing.T) {
	srv := concurrencyServer(1)
	blocked := newBlockingHandler()
	wrapped := srv.keyConcurrency(blocked)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- serve(t, wrapped, "key-a", "198.51.100.7:1000") }()
	<-blocked.started // the first request now holds the only slot

	if got := srv.concurrency.InUse(rateLimitKeyOf("key-a")); got != 1 {
		t.Fatalf("InUse while the first request runs = %d, want 1", got)
	}

	rec := serve(t, wrapped, "key-a", "198.51.100.7:1001")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(concurrencyLimitHeader); got != "1" {
		t.Fatalf("%s = %q, want 1", concurrencyLimitHeader, got)
	}
	if got := rec.Header().Get(concurrencyInUseHeader); got != "1" {
		t.Fatalf("%s = %q, want 1", concurrencyInUseHeader, got)
	}
	if got := rec.Header().Get("Retry-After"); got == "" {
		t.Fatal("a 429 without Retry-After tells the caller nothing")
	}
	if msg := decodeError(t, rec); msg != ErrConcurrencyLimited.Message {
		t.Fatalf("error = %q, want %q", msg, ErrConcurrencyLimited.Message)
	}

	// A second key has its own budget and must not be refused.
	otherDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { otherDone <- serve(t, wrapped, "key-b", "198.51.100.8:1000") }()
	select {
	case <-blocked.started:
		// Reached the handler, which is what "not refused" means here.
	case <-time.After(2 * time.Second):
		t.Fatal("a different key was blocked by the first key's cap")
	}

	close(blocked.release)
	<-first
	<-otherDone
	if got := srv.concurrency.InUse(rateLimitKeyOf("key-a")); got != 0 {
		t.Fatalf("InUse after the request finished = %d, want 0", got)
	}
}

// A finished request must hand its slot back, otherwise the cap becomes a one-shot
// budget and every caller is locked out after its first crawl.
func TestKeyConcurrencyReleasesAfterCompletion(t *testing.T) {
	srv := concurrencyServer(1)
	blocked := newBlockingHandler()
	wrapped := srv.keyConcurrency(blocked)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- serve(t, wrapped, "key-a", "198.51.100.7:1000") }()
	<-blocked.started
	close(blocked.release)
	if rec := <-done; rec.Code != http.StatusOK {
		t.Fatalf("first request status = %d", rec.Code)
	}

	// The handler is now unused, so a second request runs to completion immediately.
	second := serve(t, wrapped, "key-a", "198.51.100.7:1000")
	if second.Code != http.StatusOK {
		t.Fatalf("second request status = %d, want 200: the slot was not released", second.Code)
	}
}

// A handler that returns an error or panics must still release; the defer is the
// whole reason the release is idempotent.
func TestKeyConcurrencyReleasesOnErrorPaths(t *testing.T) {
	srv := concurrencyServer(1)

	failing := srv.keyConcurrency(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	for i := 0; i < 3; i++ {
		if rec := serve(t, failing, "key-a", "198.51.100.7:1000"); rec.Code != http.StatusBadRequest {
			t.Fatalf("attempt %d status = %d, want 400: the slot leaked", i, rec.Code)
		}
	}
	panicking := srv.keyConcurrency(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))
	func() {
		defer func() { _ = recover() }()
		serve(t, panicking, "key-a", "198.51.100.7:1000")
	}()
	if got := srv.concurrency.InUse(rateLimitKeyOf("key-a")); got != 0 {
		t.Fatalf("InUse after a panic = %d, want 0", got)
	}
}

// An unset cap must not touch the tracker at all: a deployment that never asked for
// this should get byte-for-byte the old behaviour.
func TestKeyConcurrencyDisabled(t *testing.T) {
	for _, limit := range []int{0, -1} {
		srv := concurrencyServer(limit)
		h := srv.keyConcurrency(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		for i := 0; i < 5; i++ {
			if rec := serve(t, h, "key-a", "198.51.100.7:1000"); rec.Code != http.StatusOK {
				t.Fatalf("limit %d: request %d status = %d, want 200", limit, i, rec.Code)
			}
		}
		if srv.concurrency.Active() != 0 {
			t.Fatalf("limit %d tracked callers while disabled", limit)
		}
	}
	// A nil tracker is the same story: the middleware asks before it does anything.
	var nilServer Server
	nilServer.cfg = &config.Config{}
	h := nilServer.keyConcurrency(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	if rec := serve(t, h, "key-a", "198.51.100.7:1000"); rec.Code != http.StatusOK {
		t.Fatalf("nil tracker status = %d", rec.Code)
	}
}

// With authentication off, the identity is the peer address, so two callers from one
// host share a budget and two hosts do not.
func TestKeyConcurrencyAnonymousUsesAddress(t *testing.T) {
	srv := concurrencyServer(1)
	blocked := newBlockingHandler()
	wrapped := srv.keyConcurrency(blocked)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- serve(t, wrapped, "", "203.0.113.5:4000") }()
	<-blocked.started

	if rec := serve(t, wrapped, "", "203.0.113.5:4001"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("same address, new port: status = %d, want 429 (the bucket is the host)", rec.Code)
	}
	other := make(chan *httptest.ResponseRecorder, 1)
	go func() { other <- serve(t, wrapped, "", "203.0.113.6:4000") }()
	select {
	case <-blocked.started:
	case <-time.After(2 * time.Second):
		t.Fatal("a different address was blocked by the first host's cap")
	}

	close(blocked.release)
	<-done
	<-other
}

// The wrapper must be on /crawl and /map and nowhere else. A cap on /search would
// refuse work that never competes for the fetch pool.
func TestKeyConcurrencyIsMountedOnlyOnFanOutRoutes(t *testing.T) {
	cfg, err := config.LoadFrom(func(string) string { return "" })
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	srv := NewServer(Deps{
		Config:      cfg,
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Concurrency: security.NewConcurrency(1),
	})
	router := srv.Router()

	// Occupy the only slot for the identity these requests will present.
	release, _, ok := srv.concurrency.TryAcquire("ip:127.0.0.1")
	if !ok {
		t.Fatal("could not occupy the slot")
	}
	defer release()

	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/crawl"},
		{http.MethodPost, "/map"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.RemoteAddr = "127.0.0.1:5000"
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("%s %s status = %d, want 429: the cap is not mounted there", tc.method, tc.path, rec.Code)
		}
	}

	// GET /usage is cheap and must never be refused by this middleware.
	req := httptest.NewRequest(http.MethodGet, "/usage", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code == http.StatusTooManyRequests && rec.Header().Get(concurrencyLimitHeader) != "" {
		t.Fatalf("GET /usage was refused by the concurrency cap: %s", rec.Body.String())
	}
}

// The header values have to describe the moment of rejection, not the configured
// maximum: a caller deciding whether to retry needs "2 of 2 busy", not "2".
func TestKeyConcurrencyHeadersDescribeTheMoment(t *testing.T) {
	srv := concurrencyServer(2)
	releaseA, _, _ := srv.concurrency.TryAcquire(rateLimitKeyOf("key-a"))
	releaseB, _, _ := srv.concurrency.TryAcquire(rateLimitKeyOf("key-a"))
	defer releaseA()
	defer releaseB()

	wrapped := srv.keyConcurrency(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("the handler ran despite a full budget")
	}))
	rec := serve(t, wrapped, "key-a", "198.51.100.7:1000")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get(concurrencyLimitHeader); got != strconv.Itoa(2) {
		t.Fatalf("%s = %q, want 2", concurrencyLimitHeader, got)
	}
	if got := rec.Header().Get(concurrencyInUseHeader); got != strconv.Itoa(2) {
		t.Fatalf("%s = %q, want 2 in use", concurrencyInUseHeader, got)
	}
}

// rateLimitKeyOf is the tracker identity for a presenting key, kept next to the
// tests so an assertion cannot accidentally check a different bucket.
func rateLimitKeyOf(token string) string {
	req := httptest.NewRequest(http.MethodPost, "/crawl", nil)
	req = req.WithContext(WithAPIKey(req.Context(), token))
	return rateLimitKey(req)
}
