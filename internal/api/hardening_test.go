package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/research"
	"github.com/astralabs/tavilyd/internal/security"
)

func researchGet(t *testing.T, base, id, key string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+"/research/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// A report is as sensitive as the query that produced it: reading it needs a
// valid credential, and only the key that created the job may read it.
func TestResearchGetRequiresCredentialAndOwnership(t *testing.T) {
	env := newTestEnv(t, map[string]string{"API_KEY": testKey + ",secondkey"})
	stub := &stubResearch{}
	env.srv.research = stub

	res := env.post(t, "/research", map[string]any{"input": "who owns this report", "model": "mini"}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("create: %d %s", res.status, res.body)
	}
	id := stub.job.ID
	if id == "" {
		t.Fatal("stub did not receive a job id")
	}
	stub.job.Status = research.StatusCompleted
	stub.job.Content = "secret report body"

	if code, body := researchGet(t, env.server.URL, id, ""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated read: %d %s (want 401)", code, body)
	}
	if code, body := researchGet(t, env.server.URL, id, "nonsense"); code != http.StatusUnauthorized {
		t.Fatalf("bad key read: %d %s (want 401)", code, body)
	}
	if code, body := researchGet(t, env.server.URL, id, "secondkey"); code != http.StatusNotFound {
		t.Fatalf("cross-tenant read: %d %s (want 404, not a leak)", code, body)
	}
	code, body := researchGet(t, env.server.URL, id, testKey)
	if code != http.StatusOK {
		t.Fatalf("owner read: %d %s", code, body)
	}
	if !strings.Contains(body, "secret report body") {
		t.Fatalf("owner did not get the report: %s", body)
	}

	// Jobs stored before identities existed carry the shared marker and stay
	// readable, otherwise the deploy locks users out of their own reports.
	stub.job.Key = "anonymous"
	if code, body := researchGet(t, env.server.URL, id, "secondkey"); code != http.StatusOK {
		t.Fatalf("legacy job read: %d %s (want 200)", code, body)
	}
}

func okHandler(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

func doLimited(t *testing.T, h http.Handler, token, remote string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/search", nil)
	req.RemoteAddr = remote
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// A garbage Authorization header used to mint a fresh bucket per request, which
// both bypassed the limit and grew the bucket map without bound.
func TestRateLimitIgnoresUnverifiedTokens(t *testing.T) {
	auth := security.NewAuthenticator([]string{"good-key"})
	limiter := security.NewRateLimiter(0.001, 2, time.Minute)
	h := Chain(http.HandlerFunc(okHandler),
		APIKeyContextMiddleware(auth, nil),
		RateLimitMiddleware(limiter, nil),
	)

	ip := "203.0.113.9:4000"
	if c := doLimited(t, h, "random-1", ip); c != http.StatusOK {
		t.Fatalf("first request: %d", c)
	}
	if c := doLimited(t, h, "random-2", ip); c != http.StatusOK {
		t.Fatalf("second request: %d", c)
	}
	if c := doLimited(t, h, "random-3", ip); c != http.StatusTooManyRequests {
		t.Fatalf("rotating tokens bypassed the limiter: %d (want 429)", c)
	}
	// A verified key gets its own bucket instead of the address bucket.
	if c := doLimited(t, h, "good-key", ip); c != http.StatusOK {
		t.Fatalf("valid key shared the exhausted address bucket: %d", c)
	}
	// And another address is unaffected.
	if c := doLimited(t, h, "", "198.51.100.7:5000"); c != http.StatusOK {
		t.Fatalf("unrelated address was limited: %d", c)
	}
}

// max_results: 0 used to answer with an empty payload that was then cached under
// the same key as a normal request, poisoning it for everyone.
func TestSearchRejectsZeroMaxResults(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/search", map[string]any{"query": "x", "max_results": 0}, testKey)
	if res.status != http.StatusBadRequest {
		t.Fatalf("max_results=0 => %d %s (want 400)", res.status, res.body)
	}
}

// The typed-nil manager is not a nil interface: guarding it keeps
// /research/{id} a 503 instead of a recovered panic.
func TestResearchGetWithoutManagerIsNotAPanic(t *testing.T) {
	env := newTestEnv(t, nil)
	env.srv.research = nil
	code, body := researchGet(t, env.server.URL, "anything", testKey)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("research disabled => %d %s (want 503)", code, body)
	}
}

var _ = context.Background
