package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// memIdempotencyStore is the in-memory stand-in for the cache, so these tests do
// not need Redis.
type memIdempotencyStore struct {
	mu   sync.Mutex
	data map[string][]byte
	gets int32
	sets int32
}

func newMemStore() *memIdempotencyStore {
	return &memIdempotencyStore{data: make(map[string][]byte)}
}

func (m *memIdempotencyStore) Get(_ context.Context, key string) ([]byte, bool) {
	atomic.AddInt32(&m.gets, 1)
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.data[key]
	if !ok {
		return nil, false
	}
	return value, true
}

func (m *memIdempotencyStore) Set(_ context.Context, key string, value []byte, _ time.Duration) {
	atomic.AddInt32(&m.sets, 1)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = value
}

// countingHandler counts executions and returns a body that encodes the count, so
// a replayed response is easy to tell apart from a fresh one.
type countingHandler struct {
	calls   int32
	status  int
	delay   time.Duration
	stream  bool
	payload string
}

func (h *countingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := atomic.AddInt32(&h.calls, 1)
	if h.delay > 0 {
		select {
		case <-time.After(h.delay):
		case <-r.Context().Done():
		}
	}
	if h.stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: first\n\n")
		_, _ = io.WriteString(w, "data: second\n\n")
		return
	}
	status := h.status
	if status == 0 {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Timing", "total=1")
	w.WriteHeader(status)
	body := h.payload
	if body == "" {
		body = fmt.Sprintf(`{"execution":%d}`, n)
	}
	_, _ = io.WriteString(w, body)
}

// request builds a POST that carries the given idempotency key and caller.
func idemRequest(t *testing.T, key, caller string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/search", strings.NewReader(`{"query":"q"}`))
	if key != "" {
		r.Header.Set(idempotencyHeader, key)
	}
	if caller != "" {
		r = r.WithContext(WithAPIKey(r.Context(), caller))
	}
	return r
}

func newTestIdem(store idempotencyStore) *idempotencyMiddleware {
	return newIdempotencyMiddleware(store, time.Hour, 0, nil)
}

// The whole point: the second identical request must not reach the handler.
func TestIdempotentReplayExecutesOnce(t *testing.T) {
	store := newMemStore()
	handler := &countingHandler{}
	mw := newTestIdem(store)
	wrapped := mw.Middleware(handler)

	first := httptest.NewRecorder()
	wrapped.ServeHTTP(first, idemRequest(t, "order-1234", "key-a"))
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d", first.Code)
	}
	if got := handler.calls; got != 1 {
		t.Fatalf("handler calls after first request = %d, want 1", got)
	}

	second := httptest.NewRecorder()
	wrapped.ServeHTTP(second, idemRequest(t, "order-1234", "key-a"))
	if handler.calls != 1 {
		t.Fatalf("handler ran again on replay: calls = %d", handler.calls)
	}
	if second.Code != first.Code {
		t.Fatalf("replay status = %d, want %d", second.Code, first.Code)
	}
	if second.Body.String() != first.Body.String() {
		t.Fatalf("replay body = %q, want %q", second.Body.String(), first.Body.String())
	}
	if got := second.Header().Get(idempotencyReplayHeader); got != "true" {
		t.Fatalf("%s = %q, want true", idempotencyReplayHeader, got)
	}
	// Replayed headers come back too, so the caller sees the same shapes.
	if got := second.Header().Get("X-Timing"); got != "total=1" {
		t.Fatalf("X-Timing not replayed: %q", got)
	}
	if got := second.Header().Get("Content-Type"); !strings.Contains(got, "json") {
		t.Fatalf("Content-Type not replayed: %q", got)
	}
	// The replay must not be marked first-time.
	if got := first.Header().Get(idempotencyReplayHeader); got != "" {
		t.Fatalf("first execution flagged as replay: %q", got)
	}
}

func TestIdempotentDifferentKeysExecuteSeparately(t *testing.T) {
	store := newMemStore()
	handler := &countingHandler{}
	wrapped := newTestIdem(store).Middleware(handler)

	wrapped.ServeHTTP(httptest.NewRecorder(), idemRequest(t, "key-one-1", "key-a"))
	wrapped.ServeHTTP(httptest.NewRecorder(), idemRequest(t, "key-two-2", "key-a"))
	if handler.calls != 2 {
		t.Fatalf("handler calls = %d, want 2", handler.calls)
	}
}

func TestIdempotentWithoutKeyAlwaysExecutes(t *testing.T) {
	store := newMemStore()
	handler := &countingHandler{}
	wrapped := newTestIdem(store).Middleware(handler)

	for i := 0; i < 3; i++ {
		wrapped.ServeHTTP(httptest.NewRecorder(), idemRequest(t, "", "key-a"))
	}
	if handler.calls != 3 {
		t.Fatalf("handler calls = %d, want 3", handler.calls)
	}
	if store.sets != 0 {
		t.Fatalf("nothing should be stored without a key, got %d writes", store.sets)
	}
}

// A 5xx means "try again": pinning it would turn a transient failure into a
// permanent one for that key.
func TestIdempotentServerErrorIsNotStored(t *testing.T) {
	store := newMemStore()
	handler := &countingHandler{status: http.StatusBadGateway}
	wrapped := newTestIdem(store).Middleware(handler)

	wrapped.ServeHTTP(httptest.NewRecorder(), idemRequest(t, "retry-me-1", "key-a"))
	wrapped.ServeHTTP(httptest.NewRecorder(), idemRequest(t, "retry-me-1", "key-a"))
	if handler.calls != 2 {
		t.Fatalf("handler calls = %d, want 2 (5xx must not be replayed)", handler.calls)
	}
	if store.sets != 0 {
		t.Fatalf("5xx response was stored (%d writes)", store.sets)
	}
}

// Two racing retries must not both create a job.
func TestIdempotentConcurrentRetriesExecuteOnce(t *testing.T) {
	store := newMemStore()
	handler := &countingHandler{delay: 40 * time.Millisecond}
	wrapped := newTestIdem(store).Middleware(handler)

	const n = 8
	var wg sync.WaitGroup
	bodies := make([]string, n)
	codes := make([]int, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, idemRequest(t, "race-key-001", "key-a"))
			bodies[i], codes[i] = rec.Body.String(), rec.Code
		}(i)
	}
	wg.Wait()

	if handler.calls != 1 {
		t.Fatalf("handler ran %d times for one key, want 1", handler.calls)
	}
	for i := 0; i < n; i++ {
		if codes[i] != http.StatusOK {
			t.Fatalf("request %d status = %d", i, codes[i])
		}
		if bodies[i] != bodies[0] {
			t.Fatalf("request %d body = %q, want %q", i, bodies[i], bodies[0])
		}
	}
}

// A key that cannot be stored safely must not silently drop the guarantee.
func TestIdempotentInvalidKeyIsReportedAndIgnored(t *testing.T) {
	store := newMemStore()
	handler := &countingHandler{}
	wrapped := newTestIdem(store).Middleware(handler)

	for _, bad := range []string{"short", strings.Repeat("x", 200), "has space here", "line\nbreak"} {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, idemRequest(t, bad, "key-a"))
		if got := rec.Header().Get(idempotencyReplayHeader); got != "ignored-invalid-key" {
			t.Fatalf("key %q: header = %q", bad, got)
		}
	}
	if handler.calls != 4 {
		t.Fatalf("handler calls = %d, want 4", handler.calls)
	}
}

// An event stream cannot be replayed; the retry has to run for real.
func TestIdempotentStreamIsNotReplayed(t *testing.T) {
	store := newMemStore()
	handler := &countingHandler{stream: true}
	wrapped := newTestIdem(store).Middleware(handler)

	first := httptest.NewRecorder()
	wrapped.ServeHTTP(first, idemRequest(t, "stream-key-1", "key-a"))
	second := httptest.NewRecorder()
	wrapped.ServeHTTP(second, idemRequest(t, "stream-key-1", "key-a"))

	if handler.calls != 2 {
		t.Fatalf("stream was replayed: handler calls = %d, want 2", handler.calls)
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("stream bodies differ: %q vs %q", first.Body.String(), second.Body.String())
	}
	if store.sets != 0 {
		t.Fatalf("stream was stored (%d writes)", store.sets)
	}
}

// A response too large to keep must still reach the client, and the retry must
// execute rather than receive a truncated body.
func TestIdempotentOversizedResponseNotStored(t *testing.T) {
	store := newMemStore()
	handler := &countingHandler{payload: strings.Repeat("a", 4096)}
	wrapped := newIdempotencyMiddleware(store, time.Hour, 64, nil).Middleware(handler)

	first := httptest.NewRecorder()
	wrapped.ServeHTTP(first, idemRequest(t, "big-body-01", "key-a"))
	if first.Body.Len() != 4096 {
		t.Fatalf("client received %d bytes, want 4096", first.Body.Len())
	}
	wrapped.ServeHTTP(httptest.NewRecorder(), idemRequest(t, "big-body-01", "key-a"))
	if handler.calls != 2 {
		t.Fatalf("oversized response was replayed: calls = %d", handler.calls)
	}
	if store.sets != 0 {
		t.Fatalf("oversized response was stored (%d writes)", store.sets)
	}
}

// Keys are namespaced per caller: the same string from two tenants is two
// different operations.
func TestIdempotentScopeIsPerCaller(t *testing.T) {
	store := newMemStore()
	handler := &countingHandler{}
	wrapped := newTestIdem(store).Middleware(handler)

	wrapped.ServeHTTP(httptest.NewRecorder(), idemRequest(t, "shared-key-1", "tenant-a"))
	wrapped.ServeHTTP(httptest.NewRecorder(), idemRequest(t, "shared-key-1", "tenant-b"))
	if handler.calls != 2 {
		t.Fatalf("tenants shared an idempotency entry: calls = %d, want 2", handler.calls)
	}

	// ... and the same tenant replays as expected.
	wrapped.ServeHTTP(httptest.NewRecorder(), idemRequest(t, "shared-key-1", "tenant-a"))
	if handler.calls != 2 {
		t.Fatalf("same tenant did not replay: calls = %d, want 2", handler.calls)
	}
}

func TestIdempotentIgnoresNonPost(t *testing.T) {
	store := newMemStore()
	handler := &countingHandler{}
	wrapped := newTestIdem(store).Middleware(handler)

	for i := 0; i < 2; i++ {
		r := httptest.NewRequest(http.MethodGet, "/search", nil)
		r.Header.Set(idempotencyHeader, "get-key-123")
		wrapped.ServeHTTP(httptest.NewRecorder(), r)
	}
	if handler.calls != 2 {
		t.Fatalf("GET was replayed: calls = %d, want 2", handler.calls)
	}
}

func TestIdempotentDisabledWhenTTLZero(t *testing.T) {
	store := newMemStore()
	handler := &countingHandler{}
	wrapped := newIdempotencyMiddleware(store, 0, 0, nil).Middleware(handler)

	wrapped.ServeHTTP(httptest.NewRecorder(), idemRequest(t, "disabled-001", "key-a"))
	wrapped.ServeHTTP(httptest.NewRecorder(), idemRequest(t, "disabled-001", "key-a"))
	if handler.calls != 2 {
		t.Fatalf("disabled middleware still replayed: calls = %d", handler.calls)
	}
}

func TestIdempotencyStoreKeyIsStableAndScoped(t *testing.T) {
	r := idemRequest(t, "abc", "tenant-a")
	first := idempotencyStoreKey(r, "abc")
	second := idempotencyStoreKey(r, "abc")
	if first != second {
		t.Fatalf("store key is not deterministic: %q vs %q", first, second)
	}
	if !strings.HasPrefix(first, "idem:v1:") {
		t.Fatalf("unexpected key shape: %q", first)
	}
	if other := idempotencyStoreKey(idemRequest(t, "abc", "tenant-b"), "abc"); other == first {
		t.Fatal("store key does not include the caller")
	}
	if other := idempotencyStoreKey(r, "abd"); other == first {
		t.Fatal("store key does not include the client key")
	}
	// The raw values must never appear in the store key.
	if strings.Contains(first, "tenant-a") || strings.Contains(first, "abc") {
		t.Fatalf("store key leaks its inputs: %q", first)
	}
}
