package api

// Tests for the opaque session_id: the validation rules, the echo on every
// endpoint that accepts it, and the two properties that make it metadata rather
// than a request parameter - it must not enter the search cache key, and it must
// not reach SearXNG.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/astralabs/tavilyd/internal/research"
)

func TestValidateSessionIDAccepts(t *testing.T) {
	cases := []string{
		"", // no session at all
		"a",
		"sess-42",
		"team.alpha:run_7",
		"release-2026.01:node-3",
		"build.12345678", // eight digits is below the phone/card threshold
		strings.Repeat("a", SessionIDMaxLen),
		strings.Repeat("a", SessionIDMaxLen-9) + "-12345678",
	}
	for _, raw := range cases {
		got, err := validateSessionID(raw)
		if err != nil {
			t.Fatalf("validateSessionID(%q) rejected: %v", raw, err)
		}
		if got != raw {
			t.Fatalf("validateSessionID(%q) = %q; the value must be echoed unchanged", raw, got)
		}
	}
}

func TestValidateSessionIDRejects(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"too long", strings.Repeat("a", SessionIDMaxLen+1), "at most 128"},
		{"space inside", "run 7", "may only contain"},
		{"leading space", " run-7", "may only contain"},
		{"trailing newline", "run-7\n", "may only contain"},
		{"tab", "run\t7", "may only contain"},
		{"carriage return", "run\r7", "may only contain"},
		{"nul", "run\x007", "may only contain"},
		{"header injection", "run\r\nX-Evil: 1", "may only contain"},
		{"email", "user@example.com", "may only contain"},
		{"slash", "run/7", "may only contain"},
		{"non-ascii", "rün-7", "may only contain"},
		{"quote", `run"7`, "may only contain"},
		{"digits only", "4155550123", "must contain at least one letter"},
		{"phone with dashes", "415-555-0123", "must contain at least one letter"},
		{"card number", "4111111111111111", "must contain at least one letter"},
		{"ssn shaped", "123-45-6789", "must contain at least one letter"},
		{"ip literal", "10.0.0.1", "must contain at least one letter"},
		{"long digit run", "user-4155550123", "consecutive digits"},
		{"epoch milliseconds", "run-1751234567890", "consecutive digits"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateSessionID(tc.raw)
			if err == nil {
				t.Fatalf("validateSessionID(%q) accepted, want an error", tc.raw)
			}
			if !strings.Contains(err.Error(), "session_id") {
				t.Fatalf("error %q must name the field", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not explain %q", err, tc.want)
			}
		})
	}
}

// postJSON posts a JSON body to an absolute URL with the given headers, which
// env.post cannot do (it only sets the credential).
func postJSON(t *testing.T, url string, payload any, headers map[string]string) httpResult {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return httpResult{status: resp.StatusCode, body: body, header: resp.Header}
}

// getURL reads an absolute URL.
func getURL(t *testing.T, url string) httpResult {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return httpResult{status: resp.StatusCode, body: body, header: resp.Header}
}

// decoded returns the response body as a generic map, so a test can assert that a
// field is genuinely absent rather than merely empty.
func decoded(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return m
}

func TestSessionEchoOnSearchAndNews(t *testing.T) {
	env := newTestEnv(t, nil)
	for _, path := range []string{"/search", "/news"} {
		t.Run(path, func(t *testing.T) {
			const session = "run.7:node-2"
			res := env.post(t, path, map[string]any{
				"query": "session echo " + path, "max_results": 2, "session_id": session,
			}, testKey)
			if res.status != http.StatusOK {
				t.Fatalf("status %d: %s", res.status, res.body)
			}
			if got := res.header.Get(sessionHeader); got != session {
				t.Fatalf("%s header = %q, want %q", sessionHeader, got, session)
			}
			if got := decoded(t, res.body)["session_id"]; got != session {
				t.Fatalf("body session_id = %v, want %q", got, session)
			}
		})
	}
}

// A caller that never sends the field must not start seeing it.
func TestSessionAbsentWhenNotSent(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/search", map[string]any{"query": "no session", "max_results": 1}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	if got := res.header.Get(sessionHeader); got != "" {
		t.Fatalf("%s must be absent, got %q", sessionHeader, got)
	}
	if _, present := decoded(t, res.body)["session_id"]; present {
		t.Fatalf("session_id must be omitted, body: %s", res.body)
	}
}

func TestSessionRejectedOnSearchAndNews(t *testing.T) {
	env := newTestEnv(t, nil)
	for _, path := range []string{"/search", "/news"} {
		for _, bad := range []string{"run 1", "user@example.com", "4155550123", strings.Repeat("a", 129)} {
			res := env.post(t, path, map[string]any{"query": "x", "session_id": bad}, testKey)
			if res.status != http.StatusBadRequest {
				t.Fatalf("%s session_id=%q => %d, want 400 (%s)", path, bad, res.status, res.body)
			}
			body := decoded(t, res.body)
			detail, _ := body["detail"].(map[string]any)
			msg, _ := detail["error"].(string)
			if !strings.Contains(msg, "session_id") {
				t.Fatalf("%s error must name the field, got %q", path, msg)
			}
		}
	}
}

// The session is metadata: two identical queries that differ only in session_id
// must share one cached payload, and each response must echo its own id. The
// provider request count is the proof no second cache entry was created.
func TestSessionDoesNotChangeSearchCacheKey(t *testing.T) {
	env, rec := newsTestEnv(t)
	payload := func(session string) map[string]any {
		return map[string]any{"query": "cache key invariance", "max_results": 3, "session_id": session}
	}
	first := env.post(t, "/search", payload("session-alpha"), testKey)
	if first.status != http.StatusOK {
		t.Fatalf("first status %d: %s", first.status, first.body)
	}
	if got := len(rec.requests()); got != 1 {
		t.Fatalf("provider requests after the first search = %d, want 1", got)
	}
	second := env.post(t, "/search", payload("session-beta"), testKey)
	if second.status != http.StatusOK {
		t.Fatalf("second status %d: %s", second.status, second.body)
	}
	if got := len(rec.requests()); got != 1 {
		t.Fatalf("a different session_id missed the cache: provider requests = %d, want 1 (X-Timing: %q)",
			got, second.header.Get("X-Timing"))
	}
	if got := second.header.Get(sessionHeader); got != "session-beta" {
		t.Fatalf("%s on the cache hit = %q, want the caller's own id", sessionHeader, got)
	}
	var a, b SearchResponse
	_ = json.Unmarshal(first.body, &a)
	_ = json.Unmarshal(second.body, &b)
	if len(a.Results) != len(b.Results) || len(a.Results) == 0 {
		t.Fatalf("results differ: %d vs %d", len(a.Results), len(b.Results))
	}
	for i := range a.Results {
		if a.Results[i].URL != b.Results[i].URL {
			t.Fatalf("order changed at %d: %s vs %s", i, a.Results[i].URL, b.Results[i].URL)
		}
	}
	if a.SessionID != "session-alpha" || b.SessionID != "session-beta" {
		t.Fatalf("each response must echo its own session: %q, %q", a.SessionID, b.SessionID)
	}

	// The same entry serves a request that sends no session at all, and that
	// response carries no session_id.
	none := env.post(t, "/search", map[string]any{"query": "cache key invariance", "max_results": 3}, testKey)
	if none.status != http.StatusOK {
		t.Fatalf("session-less status %d: %s", none.status, none.body)
	}
	if got := len(rec.requests()); got != 1 {
		t.Fatalf("a request without session_id missed the cache: provider requests = %d, want 1", got)
	}
	if _, present := decoded(t, none.body)["session_id"]; present {
		t.Fatalf("a request that sent no session must not receive one: %s", none.body)
	}
}

// Nothing in the session string may reach the provider.
func TestSessionNotForwardedToSearXNG(t *testing.T) {
	env, rec := newsTestEnv(t)
	const session = "audit-run-42"
	res := env.post(t, "/news", map[string]any{"query": "provider isolation", "max_results": 2, "session_id": session}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	q := rec.only(t)
	if strings.Contains(q.Encode(), session) {
		t.Fatalf("session_id reached SearXNG: %s", q.Encode())
	}
	if strings.Contains(q.Get("q"), session) {
		t.Fatalf("session_id was concatenated into the provider query: %q", q.Get("q"))
	}
}

// A retried POST replays the stored response, and the replay must keep the session
// echo: the retry belongs to the same run.
func TestSessionSurvivesIdempotentReplay(t *testing.T) {
	env := newTestEnv(t, nil)
	headers := map[string]string{
		"Authorization":   "Bearer " + testKey,
		"Idempotency-Key": "session-replay-key-1",
	}
	payload := map[string]any{"query": "replay me", "max_results": 1, "session_id": "replay-run-1"}
	first := postJSON(t, env.server.URL+"/search", payload, headers)
	if first.status != http.StatusOK {
		t.Fatalf("first status %d: %s", first.status, first.body)
	}
	second := postJSON(t, env.server.URL+"/search", payload, headers)
	if second.status != http.StatusOK {
		t.Fatalf("second status %d: %s", second.status, second.body)
	}
	if got := second.header.Get("X-Idempotent-Replay"); got != "true" {
		t.Fatalf("X-Idempotent-Replay = %q, want true (X-Timing: %q)", got, second.header.Get("X-Timing"))
	}
	if got := second.header.Get(sessionHeader); got != "replay-run-1" {
		t.Fatalf("replayed %s = %q, want the session of the request", sessionHeader, got)
	}
}

func TestSessionEchoOnCrawlAndMap(t *testing.T) {
	env := newTestEnv(t, nil)
	const session = "crawl-run-3"

	crawl := env.post(t, "/crawl", map[string]any{
		"url": env.site.URL, "limit": 1, "max_depth": 1, "session_id": session,
	}, testKey)
	if crawl.status != http.StatusOK {
		t.Fatalf("crawl status %d: %s", crawl.status, crawl.body)
	}
	if got := crawl.header.Get(sessionHeader); got != session {
		t.Fatalf("crawl %s = %q, want %q", sessionHeader, got, session)
	}
	if got := decoded(t, crawl.body)["session_id"]; got != session {
		t.Fatalf("crawl body session_id = %v, want %q", got, session)
	}

	mp := env.post(t, "/map", map[string]any{
		"url": env.site.URL, "limit": 1, "max_depth": 1, "session_id": session,
	}, testKey)
	if mp.status != http.StatusOK {
		t.Fatalf("map status %d: %s", mp.status, mp.body)
	}
	if got := decoded(t, mp.body)["session_id"]; got != session {
		t.Fatalf("map body session_id = %v, want %q", got, session)
	}
}

func TestCrawlRejectsBadSession(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/crawl", map[string]any{"url": env.site.URL, "limit": 1, "session_id": "run 1"}, testKey)
	if res.status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (%s)", res.status, res.body)
	}
	// A crawl with no session at all keeps working and echoes nothing.
	ok := env.post(t, "/crawl", map[string]any{"url": env.site.URL, "limit": 1}, testKey)
	if ok.status != http.StatusOK {
		t.Fatalf("status %d: %s", ok.status, ok.body)
	}
	if _, present := decoded(t, ok.body)["session_id"]; present {
		t.Fatalf("session_id must be omitted: %s", ok.body)
	}
}

// researchHTTP serves a Server's router over a real listener, so the research echo
// is asserted over the wire (headers included) rather than on a recorder.
func researchHTTP(t *testing.T, srv *Server) string {
	t.Helper()
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	return ts.URL
}

// The research job outlives the create request, so the session has to be stored on
// the job and come back from a poll.
func TestResearchSessionPersistedAndReturned(t *testing.T) {
	rec := &browseRecorder{}
	base := researchHTTP(t, browseServer(t, rec))

	created := postJSON(t, base+"/research", map[string]any{
		"input": "raft consensus", "model": "mini", "session_id": "research-run-9",
	}, nil)
	if created.status != http.StatusOK {
		t.Fatalf("create status %d: %s", created.status, created.body)
	}
	if got := created.header.Get(sessionHeader); got != "research-run-9" {
		t.Fatalf("create %s = %q", sessionHeader, got)
	}
	if got := decoded(t, created.body)["session_id"]; got != "research-run-9" {
		t.Fatalf("create body session_id = %v", got)
	}
	job := rec.created()
	if job == nil || job.SessionID != "research-run-9" {
		t.Fatalf("job does not carry the session: %+v", job)
	}

	// A completed poll answers the same way, from the stored job.
	job.Status = research.StatusCompleted
	job.Content = "Report [1]"
	job.Sources = []research.Source{{ID: 1, Title: "x", URL: "https://example.com"}}
	rec.mu.Lock()
	rec.get = job
	rec.mu.Unlock()

	polled := getURL(t, base+"/research/"+job.ID)
	if polled.status != http.StatusOK {
		t.Fatalf("get status %d: %s", polled.status, polled.body)
	}
	if got := polled.header.Get(sessionHeader); got != "research-run-9" {
		t.Fatalf("get %s = %q", sessionHeader, got)
	}
	if got := decoded(t, polled.body)["session_id"]; got != "research-run-9" {
		t.Fatalf("get body session_id = %v", got)
	}

	// A job created without a session keeps the field out of its body.
	plainRec := &browseRecorder{}
	plainBase := researchHTTP(t, browseServer(t, plainRec))
	plain := postJSON(t, plainBase+"/research", map[string]any{"input": "no session"}, nil)
	if plain.status != http.StatusOK {
		t.Fatalf("plain create status %d: %s", plain.status, plain.body)
	}
	if _, present := decoded(t, plain.body)["session_id"]; present {
		t.Fatalf("session_id must be omitted when it was never sent: %s", plain.body)
	}
}

func TestResearchRejectsBadSession(t *testing.T) {
	rec := &browseRecorder{}
	base := researchHTTP(t, browseServer(t, rec))
	res := postJSON(t, base+"/research", map[string]any{"input": "x", "session_id": "user@example.com"}, nil)
	if res.status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (%s)", res.status, res.body)
	}
	if job := rec.created(); job != nil {
		t.Fatalf("a refused request must not create a job: %+v", job)
	}
}

func TestResearchRequestSessionRoundTrip(t *testing.T) {
	for _, raw := range []string{`{"input":"x"}`, `{"input":"x","session_id":"run-1"}`} {
		var req ResearchRequest
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		if err := req.validate(); err != nil {
			t.Fatalf("validate %s: %v", raw, err)
		}
	}
	var req ResearchRequest
	if err := json.Unmarshal([]byte(`{"input":"x","session_id":"run-1"}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.SessionID != "run-1" {
		t.Fatalf("ResearchRequest.SessionID = %q", req.SessionID)
	}
	// The job's json tag is what the store persists, so it must not be "-".
	blob, err := json.Marshal(&research.Job{ID: "j1", SessionID: "run-1"})
	if err != nil {
		t.Fatalf("marshal job: %v", err)
	}
	if !strings.Contains(string(blob), `"session_id":"run-1"`) {
		t.Fatalf("the session must be persisted with the job: %s", blob)
	}
	plain, err := json.Marshal(&research.Job{ID: "j2"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), `"session_id"`) {
		t.Fatalf("a job without a session advertises one: %s", plain)
	}
}

// X-Session-Id is the header Tavily documents for /feedback, so it is accepted as
// the request spelling too: an SDK that already sets it needs no body change.
func TestSessionFromRequestHeader(t *testing.T) {
	env := newTestEnv(t, nil)
	for _, path := range []string{"/search", "/news"} {
		t.Run(path, func(t *testing.T) {
			res := postJSON(t, env.server.URL+path, map[string]any{"query": "header session " + path, "max_results": 1}, map[string]string{
				"Authorization": "Bearer " + testKey,
				sessionHeader:   "header-run-5",
			})
			if res.status != http.StatusOK {
				t.Fatalf("status %d: %s", res.status, res.body)
			}
			if got := decoded(t, res.body)["session_id"]; got != "header-run-5" {
				t.Fatalf("body session_id = %v, want the header value", got)
			}
			if got := res.header.Get(sessionHeader); got != "header-run-5" {
				t.Fatalf("response %s = %q", sessionHeader, got)
			}
		})
	}
}

func TestSessionHeaderAndBodyMustAgree(t *testing.T) {
	env := newTestEnv(t, nil)
	payload := map[string]any{"query": "two sessions", "max_results": 1, "session_id": "body-run-1"}
	conflict := postJSON(t, env.server.URL+"/search", payload, map[string]string{
		"Authorization": "Bearer " + testKey,
		sessionHeader:   "header-run-2",
	})
	if conflict.status != http.StatusBadRequest {
		t.Fatalf("conflicting session => %d, want 400 (%s)", conflict.status, conflict.body)
	}
	if !strings.Contains(string(conflict.body), "disagree") {
		t.Fatalf("conflict error must explain itself: %s", conflict.body)
	}
	agree := postJSON(t, env.server.URL+"/search", payload, map[string]string{
		"Authorization": "Bearer " + testKey,
		sessionHeader:   "body-run-1",
	})
	if agree.status != http.StatusOK {
		t.Fatalf("matching session => %d (%s)", agree.status, agree.body)
	}
}

func TestSessionHeaderValueValidated(t *testing.T) {
	env := newTestEnv(t, nil)
	res := postJSON(t, env.server.URL+"/search", map[string]any{"query": "bad header"}, map[string]string{
		"Authorization": "Bearer " + testKey,
		sessionHeader:   "user@example.com",
	})
	if res.status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (%s)", res.status, res.body)
	}
}

// The same resolution runs on the crawl family and on research, so the header
// spelling is not a /search-only feature.
func TestSessionFromHeaderOnCrawlAndResearch(t *testing.T) {
	env := newTestEnv(t, nil)
	crawl := postJSON(t, env.server.URL+"/crawl", map[string]any{"url": env.site.URL, "limit": 1, "max_depth": 1}, map[string]string{
		"Authorization": "Bearer " + testKey,
		sessionHeader:   "crawl-header-1",
	})
	if crawl.status != http.StatusOK {
		t.Fatalf("crawl status %d: %s", crawl.status, crawl.body)
	}
	if got := decoded(t, crawl.body)["session_id"]; got != "crawl-header-1" {
		t.Fatalf("crawl body session_id = %v, want the header value", got)
	}

	rec := &browseRecorder{}
	base := researchHTTP(t, browseServer(t, rec))
	research := postJSON(t, base+"/research", map[string]any{"input": "header session"}, map[string]string{
		sessionHeader: "research-header-1",
	})
	if research.status != http.StatusOK {
		t.Fatalf("research status %d: %s", research.status, research.body)
	}
	if got := decoded(t, research.body)["session_id"]; got != "research-header-1" {
		t.Fatalf("research body session_id = %v, want the header value", got)
	}
	if job := rec.created(); job == nil || job.SessionID != "research-header-1" {
		t.Fatalf("job does not carry the header session: %+v", job)
	}
}
