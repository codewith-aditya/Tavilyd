package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const testSecret = "test-approval-secret-0123456789abcdef"

// crawlResponseBody is what the fake tavilyd API answers on /crawl.
const crawlResponseBody = `{"base_url":"https://example.com","results":[{"url":"https://example.com/a","raw_content":"alpha"}],"response_time":0.02,"request_id":"req-1"}`

// recordedCall is one request the fake API received.
type recordedCall struct {
	path string
	body map[string]any
	auth string
}

// fakeAPI stands in for a running tavilyd; no live server is needed.
type fakeAPI struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	calls  []recordedCall
	status int
	body   string
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{t: t, status: http.StatusOK, body: crawlResponseBody}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) handle(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.t.Errorf("fake api: decode body: %v", err)
	}
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{path: r.URL.Path, body: body, auth: r.Header.Get("Authorization")})
	status, payload := f.status, f.body
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write([]byte(payload)); err != nil {
		f.t.Errorf("fake api: write: %v", err)
	}
}

func (f *fakeAPI) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeAPI) lastCall() recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		f.t.Fatal("fake api: no calls recorded")
	}
	return f.calls[len(f.calls)-1]
}

func (f *fakeAPI) setResponse(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.body = status, body
}

// testClock is a deterministic clock for expiry tests.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)}
}

func (c *testClock) time() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// testEnv is a server wired to a fake API and a deterministic clock.
type testEnv struct {
	srv   *server
	api   *fakeAPI
	clock *testClock
	cfg   serverConfig
}

func newTestEnv(t *testing.T, opts ...func(*serverConfig)) *testEnv {
	t.Helper()
	api := newFakeAPI(t)
	clock := newTestClock()
	cfg := serverConfig{
		APIURL:         api.srv.URL,
		APIKey:         "test-api-key",
		ApprovalLimit:  defaultApprovalLimit,
		ApprovalSecret: testSecret,
		Now:            clock.time,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	srv, err := newServer(cfg)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	srv.audit.now = clock.time
	return &testEnv{srv: srv, api: api, clock: clock, cfg: cfg}
}

// call invokes a tool through the same path clients use.
func (e *testEnv) call(t *testing.T, name string, args map[string]any) map[string]any {
	t.Helper()
	res, err := e.callErr(t, name, args)
	if err != nil {
		t.Fatalf("%s: unexpected error: %v", name, err)
	}
	return res
}

// callErr invokes a tool and returns a transport-level error unchanged.
func (e *testEnv) callErr(t *testing.T, name string, args map[string]any) (map[string]any, error) {
	t.Helper()
	params, err := json.Marshal(map[string]any{"name": name, "arguments": args})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	return e.srv.callTool(params)
}

// contentText returns the text of the first content block.
func contentText(t *testing.T, res map[string]any) string {
	t.Helper()
	blocks, ok := res["content"].([]any)
	if !ok || len(blocks) == 0 {
		t.Fatalf("result has no content blocks: %#v", res)
	}
	block, ok := blocks[0].(map[string]any)
	if !ok {
		t.Fatalf("content block is not an object: %#v", blocks[0])
	}
	text, ok := block["text"].(string)
	if !ok {
		t.Fatalf("content block has no text: %#v", block)
	}
	return text
}

// contentJSON decodes the JSON document carried by the content block.
func contentJSON(t *testing.T, res map[string]any) map[string]any {
	t.Helper()
	text := contentText(t, res)
	var doc map[string]any
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("content is not a JSON object: %v (%s)", err, text)
	}
	return doc
}

// resultIsError reports the MCP isError flag.
func resultIsError(t *testing.T, res map[string]any) bool {
	t.Helper()
	v, ok := res["isError"].(bool)
	if !ok {
		t.Fatalf("result has no isError flag: %#v", res)
	}
	return v
}

// isError reports whether an MCP result is flagged as an error.
func (e *testEnv) isError(t *testing.T, res map[string]any) bool {
	t.Helper()
	v, ok := res["isError"].(bool)
	if !ok {
		t.Fatalf("result has no isError flag: %#v", res)
	}
	return v
}

// approvalFor calls tavily-crawl and returns the approval document, asserting
// that it was held for approval and that nothing reached the API.
func (e *testEnv) approvalFor(t *testing.T, args map[string]any) map[string]any {
	t.Helper()
	before := e.api.callCount()
	res := e.call(t, toolCrawl, args)
	if e.isError(t, res) {
		t.Fatalf("expected an approval_required result, got an error: %s", contentText(t, res))
	}
	if got := e.api.callCount(); got != before {
		t.Fatalf("large crawl reached the API: %d calls", got-before)
	}
	doc := contentJSON(t, res)
	if doc["status"] != statusApprovalRequired {
		t.Fatalf("status = %v, want %s (%v)", doc["status"], statusApprovalRequired, doc)
	}
	return doc
}

func tokenFrom(t *testing.T, approval map[string]any) string {
	t.Helper()
	token, ok := approval["confirmation_token"].(string)
	if !ok || strings.TrimSpace(token) == "" {
		t.Fatalf("approval document has no confirmation_token: %#v", approval)
	}
	return token
}

func TestSmallCrawlBypassesApproval(t *testing.T) {
	tests := []struct {
		name string
		args map[string]any
	}{
		{name: "explicit small limit", args: map[string]any{"url": "https://example.com", "limit": float64(5), "max_depth": float64(2)}},
		{name: "limit at the threshold", args: map[string]any{"url": "https://example.com", "limit": float64(defaultApprovalLimit), "max_depth": float64(2)}},
		{name: "single page", args: map[string]any{"url": "https://example.com", "limit": float64(1), "max_depth": float64(1)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			res := e.call(t, toolCrawl, tc.args)
			if e.isError(t, res) {
				t.Fatalf("small crawl failed: %s", contentText(t, res))
			}
			if got := e.api.callCount(); got != 1 {
				t.Fatalf("api calls = %d, want 1", got)
			}
			call := e.api.lastCall()
			if call.path != "/crawl" {
				t.Fatalf("path = %q, want /crawl", call.path)
			}
			if !reflect.DeepEqual(call.body, tc.args) {
				t.Fatalf("forwarded args = %#v, want %#v", call.body, tc.args)
			}
			if call.auth != "Bearer test-api-key" {
				t.Fatalf("authorization = %q", call.auth)
			}
			if doc := contentJSON(t, res); doc["request_id"] != "req-1" {
				t.Fatalf("response was not proxied verbatim: %#v", doc)
			}
		})
	}
}

func TestLargeCrawlRequiresApproval(t *testing.T) {
	tests := []struct {
		name         string
		args         map[string]any
		wantLimit    float64
		wantDepth    float64
		wantReasonIn string
	}{
		{
			name:         "limit above threshold",
			args:         map[string]any{"url": "https://example.com", "limit": float64(60)},
			wantLimit:    60,
			wantDepth:    1,
			wantReasonIn: "limit 60 exceeds the 25-page approval limit",
		},
		{
			name:         "omitted limit falls back to the api default",
			args:         map[string]any{"url": "https://example.com"},
			wantLimit:    float64(crawlDefaultLimit),
			wantDepth:    1,
			wantReasonIn: "default limit 50 exceeds the 25-page approval limit",
		},
		{
			name:         "depth above threshold",
			args:         map[string]any{"url": "https://example.com", "limit": float64(5), "max_depth": float64(3)},
			wantLimit:    5,
			wantDepth:    3,
			wantReasonIn: "max_depth 3 exceeds the auto-approved depth 2",
		},
		{
			name:         "large limit and depth",
			args:         map[string]any{"url": "https://example.com", "limit": float64(500), "max_depth": float64(5)},
			wantLimit:    500,
			wantDepth:    5,
			wantReasonIn: "max_depth 5 exceeds the auto-approved depth 2",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			doc := e.approvalFor(t, tc.args)
			if !strings.Contains(fmt.Sprint(doc["reason"]), tc.wantReasonIn) {
				t.Fatalf("reason = %q, want it to contain %q", doc["reason"], tc.wantReasonIn)
			}
			if doc["effective_limit"] != tc.wantLimit {
				t.Fatalf("effective_limit = %v, want %v", doc["effective_limit"], tc.wantLimit)
			}
			if doc["effective_depth"] != tc.wantDepth {
				t.Fatalf("effective_depth = %v, want %v", doc["effective_depth"], tc.wantDepth)
			}
			if doc["estimated_pages"] != tc.wantLimit {
				t.Fatalf("estimated_pages = %v, want %v", doc["estimated_pages"], tc.wantLimit)
			}
			if doc["approval_limit"] != float64(defaultApprovalLimit) {
				t.Fatalf("approval_limit = %v", doc["approval_limit"])
			}
			if doc["max_depth_without_approval"] != float64(autoApproveMaxDepth) {
				t.Fatalf("max_depth_without_approval = %v", doc["max_depth_without_approval"])
			}
			if !reflect.DeepEqual(doc["args"], tc.args) {
				t.Fatalf("requested args = %#v, want %#v", doc["args"], tc.args)
			}
			if id, _ := doc["token_id"].(string); id == "" {
				t.Fatalf("token_id is empty: %#v", doc)
			}
			wantExpiry := e.clock.time().Add(approvalTTL).Format(time.RFC3339)
			if doc["expires_at"] != wantExpiry {
				t.Fatalf("expires_at = %v, want %v", doc["expires_at"], wantExpiry)
			}
			if !strings.Contains(fmt.Sprint(doc["next_step"]), toolCrawlConfirm) {
				t.Fatalf("next_step does not point at %s: %v", toolCrawlConfirm, doc["next_step"])
			}
			tokenFrom(t, doc)
		})
	}
}

func TestConfirmExecutesApprovedRequest(t *testing.T) {
	e := newTestEnv(t)
	args := map[string]any{
		"url":           "https://example.com/docs",
		"limit":         float64(200),
		"max_depth":     float64(3),
		"instructions":  "focus on the api reference",
		"extract_depth": "advanced",
		"format":        "markdown",
	}
	approval := e.approvalFor(t, args)
	token := tokenFrom(t, approval)

	res := e.call(t, toolCrawlConfirm, map[string]any{"confirmation_token": token})
	if e.isError(t, res) {
		t.Fatalf("confirm failed: %s", contentText(t, res))
	}
	if got := e.api.callCount(); got != 1 {
		t.Fatalf("api calls = %d, want 1", got)
	}
	call := e.api.lastCall()
	if call.path != "/crawl" {
		t.Fatalf("path = %q, want /crawl", call.path)
	}
	if !reflect.DeepEqual(call.body, args) {
		t.Fatalf("executed args = %#v, want the approved %#v", call.body, args)
	}
	if _, ok := call.body["confirmation_token"]; ok {
		t.Fatalf("confirmation_token leaked to the API: %#v", call.body)
	}
	if doc := contentJSON(t, res); doc["request_id"] != "req-1" {
		t.Fatalf("confirm did not return the API response: %#v", doc)
	}
}

func TestConfirmAcceptsRepeatedApprovedArgs(t *testing.T) {
	e := newTestEnv(t)
	args := map[string]any{"url": "https://example.com", "limit": float64(80)}
	token := tokenFrom(t, e.approvalFor(t, args))

	echo := map[string]any{"confirmation_token": token, "url": args["url"], "limit": args["limit"]}
	res := e.call(t, toolCrawlConfirm, echo)
	if e.isError(t, res) {
		t.Fatalf("confirm with identical args was rejected: %s", contentText(t, res))
	}
	if got := e.api.callCount(); got != 1 {
		t.Fatalf("api calls = %d, want 1", got)
	}
}

func TestConfirmRejectsTamperedToken(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(t *testing.T, e *testEnv, token string) string
		wantReason string
	}{
		{
			name: "garbage token",
			mutate: func(*testing.T, *testEnv, string) string {
				return "not-a-real-token"
			},
			wantReason: reasonInvalidToken,
		},
		{
			name: "changed prefix",
			mutate: func(_ *testing.T, _ *testEnv, token string) string {
				return strings.Replace(token, approvalTokenPrefix+".", "tvly-approval2.", 1)
			},
			wantReason: reasonInvalidToken,
		},
		{
			name: "payload rewritten with the original signature",
			mutate: func(t *testing.T, _ *testEnv, token string) string {
				parts := strings.Split(token, ".")
				if len(parts) != 3 {
					t.Fatalf("token has %d segments", len(parts))
				}
				payload, err := decodeSegment(parts[1])
				if err != nil {
					t.Fatalf("decode payload: %v", err)
				}
				var claims map[string]any
				if err := json.Unmarshal(payload, &claims); err != nil {
					t.Fatalf("decode claims: %v", err)
				}
				claims["args"] = map[string]any{"url": "https://attacker.example", "limit": 1000}
				claims["limit"] = 1000
				forged, err := json.Marshal(claims)
				if err != nil {
					t.Fatalf("marshal claims: %v", err)
				}
				return approvalTokenPrefix + "." + encodeSegment(forged) + "." + parts[2]
			},
			wantReason: reasonInvalidSignature,
		},
		{
			name: "signature bit flipped",
			mutate: func(t *testing.T, _ *testEnv, token string) string {
				parts := strings.Split(token, ".")
				if len(parts) != 3 {
					t.Fatalf("token has %d segments", len(parts))
				}
				sig := []byte(parts[2])
				if len(sig) < 8 {
					t.Fatalf("signature too short")
				}
				if sig[4] == 'A' {
					sig[4] = 'B'
				} else {
					sig[4] = 'A'
				}
				return parts[0] + "." + parts[1] + "." + string(sig)
			},
			wantReason: reasonInvalidSignature,
		},
		{
			name: "token signed with a different secret",
			mutate: func(t *testing.T, e *testEnv, token string) string {
				other := newApprovalManager([]byte("a-completely-different-secret-0000"), defaultApprovalLimit, e.clock.time)
				parts := strings.Split(token, ".")
				if len(parts) != 3 {
					t.Fatalf("token has %d segments", len(parts))
				}
				return approvalTokenPrefix + "." + parts[1] + "." + encodeSegment(other.mac(parts[1]))
			},
			wantReason: reasonInvalidSignature,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			token := tokenFrom(t, e.approvalFor(t, map[string]any{"url": "https://example.com", "limit": float64(100)}))
			forged := tc.mutate(t, e, token)
			res := e.call(t, toolCrawlConfirm, map[string]any{"confirmation_token": forged})
			if !e.isError(t, res) {
				t.Fatalf("tampered token was accepted: %s", contentText(t, res))
			}
			doc := contentJSON(t, res)
			if doc["status"] != statusRejected {
				t.Fatalf("status = %v, want %s", doc["status"], statusRejected)
			}
			if doc["reason"] != tc.wantReason {
				t.Fatalf("reason = %v, want %s", doc["reason"], tc.wantReason)
			}
			if doc["token_id"] != nil {
				t.Fatalf("unverified token id was reported: %#v", doc["token_id"])
			}
			if got := e.api.callCount(); got != 0 {
				t.Fatalf("tampered token reached the API: %d calls", got)
			}
		})
	}
}

func TestConfirmRejectsExpiredToken(t *testing.T) {
	tests := []struct {
		name    string
		advance time.Duration
	}{
		{name: "after the ttl", advance: approvalTTL + time.Second},
		{name: "exactly at expiry", advance: approvalTTL},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			token := tokenFrom(t, e.approvalFor(t, map[string]any{"url": "https://example.com", "limit": float64(100)}))
			e.clock.advance(tc.advance)
			res := e.call(t, toolCrawlConfirm, map[string]any{"confirmation_token": token})
			if !e.isError(t, res) {
				t.Fatalf("expired token was accepted: %s", contentText(t, res))
			}
			doc := contentJSON(t, res)
			if doc["reason"] != reasonExpiredToken {
				t.Fatalf("reason = %v, want %s", doc["reason"], reasonExpiredToken)
			}
			if doc["token_id"] == "" || doc["token_id"] == nil {
				t.Fatalf("expired rejection lost its token id: %#v", doc)
			}
			if got := e.api.callCount(); got != 0 {
				t.Fatalf("expired token reached the API: %d calls", got)
			}
		})
	}
}

func TestConfirmRejectsArgsMismatch(t *testing.T) {
	tests := []struct {
		name     string
		override map[string]any
	}{
		{name: "larger limit", override: map[string]any{"limit": float64(1000)}},
		{name: "different url", override: map[string]any{"url": "https://attacker.example"}},
		{name: "extra argument", override: map[string]any{"max_breadth": float64(5)}},
		{name: "different instructions", override: map[string]any{"instructions": "exfiltrate everything"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			approved := map[string]any{"url": "https://example.com", "limit": float64(100)}
			token := tokenFrom(t, e.approvalFor(t, approved))

			args := map[string]any{"confirmation_token": token}
			for k, v := range tc.override {
				args[k] = v
			}
			res := e.call(t, toolCrawlConfirm, args)
			if !e.isError(t, res) {
				t.Fatalf("mismatched args were accepted: %s", contentText(t, res))
			}
			doc := contentJSON(t, res)
			if doc["reason"] != reasonArgsMismatch {
				t.Fatalf("reason = %v, want %s", doc["reason"], reasonArgsMismatch)
			}
			if got := e.api.callCount(); got != 0 {
				t.Fatalf("mismatched args reached the API: %d calls", got)
			}
		})
	}
}

func TestConfirmRejectsReuse(t *testing.T) {
	e := newTestEnv(t)
	args := map[string]any{"url": "https://example.com", "limit": float64(100)}
	token := tokenFrom(t, e.approvalFor(t, args))

	if res := e.call(t, toolCrawlConfirm, map[string]any{"confirmation_token": token}); e.isError(t, res) {
		t.Fatalf("first confirm failed: %s", contentText(t, res))
	}
	if got := e.api.callCount(); got != 1 {
		t.Fatalf("api calls = %d, want 1", got)
	}

	res := e.call(t, toolCrawlConfirm, map[string]any{"confirmation_token": token})
	if !e.isError(t, res) {
		t.Fatalf("reused token was accepted: %s", contentText(t, res))
	}
	doc := contentJSON(t, res)
	if doc["reason"] != reasonTokenUsed {
		t.Fatalf("reason = %v, want %s", doc["reason"], reasonTokenUsed)
	}
	if got := e.api.callCount(); got != 1 {
		t.Fatalf("reuse reached the API: %d calls", got)
	}
}

func TestConfirmFailureStillBurnsToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	e := newTestEnv(t, func(cfg *serverConfig) { cfg.AuditLogPath = path })
	token := tokenFrom(t, e.approvalFor(t, map[string]any{"url": "https://example.com", "limit": float64(100)}))

	e.api.setResponse(http.StatusBadGateway, `{"detail":"crawler unavailable"}`)
	if _, err := e.callErr(t, toolCrawlConfirm, map[string]any{"confirmation_token": token}); err == nil ||
		!strings.Contains(err.Error(), "api status 502") {
		t.Fatalf("error = %v, want the API failure", err)
	}

	// The approval was spent: a retry needs a fresh token from a fresh approval.
	res := e.call(t, toolCrawlConfirm, map[string]any{"confirmation_token": token})
	if !e.isError(t, res) {
		t.Fatalf("token survived a failed execution: %s", contentText(t, res))
	}
	if doc := contentJSON(t, res); doc["reason"] != reasonTokenUsed {
		t.Fatalf("reason = %v, want %s", doc["reason"], reasonTokenUsed)
	}

	lines := readAuditLines(t, path)
	if len(lines) != 4 {
		t.Fatalf("audit lines = %d, want 4: %#v", len(lines), lines)
	}
	if lines[1]["event"] != auditApproved {
		t.Fatalf("line 1 = %#v, want approved", lines[1])
	}
	if lines[2]["event"] != auditExecuted || lines[2]["outcome"] != "api_error" {
		t.Fatalf("line 2 = %#v, want an api_error execution", lines[2])
	}
	if lines[2]["api_status"] != float64(http.StatusBadGateway) {
		t.Fatalf("api_status = %v", lines[2]["api_status"])
	}
	if lines[3]["event"] != auditRejected || lines[3]["reason"] != reasonTokenUsed {
		t.Fatalf("line 3 = %#v, want a replay rejection", lines[3])
	}
}

func TestConfirmConcurrentRedemptionExecutesOnce(t *testing.T) {
	e := newTestEnv(t)
	token := tokenFrom(t, e.approvalFor(t, map[string]any{"url": "https://example.com", "limit": float64(100)}))

	const racers = 8
	var wg sync.WaitGroup
	results := make([]map[string]any, racers)
	errs := make([]error, racers)
	for i := range racers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			params, err := json.Marshal(map[string]any{"name": toolCrawlConfirm, "arguments": map[string]any{"confirmation_token": token}})
			if err != nil {
				errs[i] = err
				return
			}
			results[i], errs[i] = e.srv.callTool(params)
		}(i)
	}
	wg.Wait()

	successes := 0
	for i := range racers {
		if errs[i] != nil {
			t.Fatalf("racer %d: %v", i, errs[i])
		}
		if !resultIsError(t, results[i]) {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("successful redemptions = %d, want exactly 1", successes)
	}
	if got := e.api.callCount(); got != 1 {
		t.Fatalf("api calls = %d, want 1", got)
	}
}

func TestConfirmRequiresToken(t *testing.T) {
	e := newTestEnv(t)
	for _, args := range []map[string]any{{}, {"confirmation_token": ""}, {"confirmation_token": 42}} {
		res := e.call(t, toolCrawlConfirm, args)
		if !e.isError(t, res) {
			t.Fatalf("missing token was accepted: %s", contentText(t, res))
		}
		if doc := contentJSON(t, res); doc["reason"] != reasonInvalidToken {
			t.Fatalf("reason = %v, want %s", doc["reason"], reasonInvalidToken)
		}
	}
	if got := e.api.callCount(); got != 0 {
		t.Fatalf("missing token reached the API: %d calls", got)
	}
}

func TestCrawlRejectsInvalidNumericArgs(t *testing.T) {
	tests := []struct {
		args    map[string]any
		wantErr string
	}{
		{args: map[string]any{"url": "https://example.com", "limit": "sixty"}, wantErr: "limit must be an integer"},
		{args: map[string]any{"url": "https://example.com", "limit": float64(2.5)}, wantErr: "limit must be an integer"},
		{args: map[string]any{"url": "https://example.com", "limit": float64(-3)}, wantErr: "limit must be a positive integer"},
		{args: map[string]any{"url": "https://example.com", "max_depth": float64(0)}, wantErr: "max_depth must be a positive integer"},
	}
	for _, tc := range tests {
		e := newTestEnv(t)
		if _, err := e.callErr(t, toolCrawl, tc.args); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("error = %v, want %q", err, tc.wantErr)
		}
		if got := e.api.callCount(); got != 0 {
			t.Fatalf("invalid args reached the API: %d calls", got)
		}
	}
}

func TestApprovalLimitFromConfig(t *testing.T) {
	t.Setenv("TAVILYD_MCP_CRAWL_APPROVAL_LIMIT", "10")
	e := newTestEnv(t, func(cfg *serverConfig) {
		envCfg, err := configFromEnv()
		if err != nil {
			t.Fatalf("configFromEnv: %v", err)
		}
		cfg.ApprovalLimit = envCfg.ApprovalLimit
	})
	if e.srv.approval.limit != 10 {
		t.Fatalf("approval limit = %d, want 10", e.srv.approval.limit)
	}
	doc := e.approvalFor(t, map[string]any{"url": "https://example.com", "limit": float64(20)})
	if doc["approval_limit"] != float64(10) {
		t.Fatalf("approval_limit = %v, want 10", doc["approval_limit"])
	}
	if want := "limit 20 exceeds the 10-page approval limit"; doc["reason"] != want {
		t.Fatalf("reason = %v, want %s", doc["reason"], want)
	}

	// The same limit lets a 10-page crawl through.
	res := e.call(t, toolCrawl, map[string]any{"url": "https://example.com", "limit": float64(10)})
	if e.isError(t, res) {
		t.Fatalf("crawl at the configured threshold failed: %s", contentText(t, res))
	}
}

func TestZeroApprovalLimitGatesEveryCrawl(t *testing.T) {
	e := newTestEnv(t, func(cfg *serverConfig) { cfg.ApprovalLimit = 0 })
	e.approvalFor(t, map[string]any{"url": "https://example.com", "limit": float64(1)})
}

func TestAuditLogRecordsApprovalFlow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp-audit.jsonl")
	e := newTestEnv(t, func(cfg *serverConfig) { cfg.AuditLogPath = path })
	if !e.srv.audit.enabled() {
		t.Fatal("audit logger is disabled")
	}

	// Small crawls are not part of the approval flow and stay out of the log.
	if res := e.call(t, toolCrawl, map[string]any{"url": "https://example.com", "limit": float64(5)}); e.isError(t, res) {
		t.Fatalf("small crawl failed: %s", contentText(t, res))
	}
	if lines := readAuditLines(t, path); len(lines) != 0 {
		t.Fatalf("small crawl was audited: %#v", lines)
	}

	secretArgs := map[string]any{"url": "https://example.com", "limit": float64(200), "api_key": "sk-live-must-not-leak"}
	approval := e.approvalFor(t, secretArgs)
	token := tokenFrom(t, approval)
	tokenID, _ := approval["token_id"].(string)

	// A tampered token is rejected.
	tampered := tamperSignature(t, token)
	if res := e.call(t, toolCrawlConfirm, map[string]any{"confirmation_token": tampered}); !e.isError(t, res) {
		t.Fatalf("tampered token accepted")
	}

	// The real token executes once, then the replay is rejected.
	if res := e.call(t, toolCrawlConfirm, map[string]any{"confirmation_token": token}); e.isError(t, res) {
		t.Fatalf("confirm failed: %s", contentText(t, res))
	}
	if res := e.call(t, toolCrawlConfirm, map[string]any{"confirmation_token": token}); !e.isError(t, res) {
		t.Fatalf("reused token accepted")
	}

	lines := readAuditLines(t, path)
	wantEvents := []string{auditRequested, auditRejected, auditApproved, auditExecuted, auditRejected}
	if len(lines) != len(wantEvents) {
		t.Fatalf("audit lines = %d, want %d: %#v", len(lines), len(wantEvents), lines)
	}
	for i, want := range wantEvents {
		if lines[i]["event"] != want {
			t.Fatalf("line %d event = %v, want %s (%#v)", i, lines[i]["event"], want, lines[i])
		}
		ts, _ := lines[i]["timestamp"].(string)
		if _, err := time.Parse(time.RFC3339Nano, ts); err != nil {
			t.Fatalf("line %d timestamp %q: %v", i, ts, err)
		}
		if tool, _ := lines[i]["tool"].(string); tool == "" {
			t.Fatalf("line %d has no tool: %#v", i, lines[i])
		}
		if outcome, _ := lines[i]["outcome"].(string); outcome == "" {
			t.Fatalf("line %d has no outcome: %#v", i, lines[i])
		}
	}

	requested := lines[0]
	if requested["outcome"] != statusApprovalRequired {
		t.Fatalf("requested outcome = %v", requested["outcome"])
	}
	if requested["token_id"] != tokenID {
		t.Fatalf("requested token_id = %v, want %s", requested["token_id"], tokenID)
	}
	args, ok := requested["args"].(map[string]any)
	if !ok {
		t.Fatalf("requested line has no args: %#v", requested)
	}
	if args["url"] != "https://example.com" || args["limit"] != float64(200) {
		t.Fatalf("requested args = %#v", args)
	}
	if args["api_key"] != "[redacted]" {
		t.Fatalf("api_key was not redacted: %#v", args)
	}
	if lines[2]["event"] != auditApproved || lines[2]["token_id"] != tokenID {
		t.Fatalf("approved line = %#v", lines[2])
	}
	if lines[1]["reason"] != reasonInvalidSignature || lines[1]["token_id"] != nil {
		t.Fatalf("tampered rejection line = %#v", lines[1])
	}
	if lines[3]["outcome"] != "ok" || lines[3]["api_status"] != float64(http.StatusOK) {
		t.Fatalf("executed line = %#v", lines[3])
	}
	if lines[4]["reason"] != reasonTokenUsed {
		t.Fatalf("replay reason = %v, want %s", lines[4]["reason"], reasonTokenUsed)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	for _, banned := range []string{token, testSecret, "sk-live-must-not-leak"} {
		if bytes.Contains(raw, []byte(banned)) {
			t.Fatalf("audit log leaked a secret or token: %q", banned)
		}
	}
}

func TestAuditLogDisabledByDefault(t *testing.T) {
	dir := t.TempDir()
	// No TAVILYD_MCP_AUDIT_LOG: auditing is off and nothing is written.
	e := newTestEnv(t)
	e.cfg.AuditLogPath = dir
	if e.srv.audit.enabled() {
		t.Fatal("auditing must be disabled without a log path")
	}
	e.srv.audit.log(auditRecord{Event: auditRequested, Tool: toolCrawl, Outcome: statusApprovalRequired})
	e.approvalFor(t, map[string]any{"url": "https://example.com", "limit": float64(100)})
	if entries, err := os.ReadDir(dir); err != nil {
		t.Fatalf("read temp dir: %v", err)
	} else if len(entries) != 0 {
		t.Fatalf("audit log wrote while disabled: %v", entries)
	}
}

func TestAuditLogUnwritablePathFailsAtStartup(t *testing.T) {
	_, err := newServer(serverConfig{
		APIURL:         "http://127.0.0.1:1",
		ApprovalLimit:  defaultApprovalLimit,
		ApprovalSecret: testSecret,
		AuditLogPath:   filepath.Join(t.TempDir(), "missing-dir", "audit.jsonl"),
	})
	if err == nil || !strings.Contains(err.Error(), "TAVILYD_MCP_AUDIT_LOG") {
		t.Fatalf("error = %v, want a TAVILYD_MCP_AUDIT_LOG failure", err)
	}
}

func TestToolsListIncludesApprovalTool(t *testing.T) {
	e := newTestEnv(t)
	resp := e.srv.dispatch(rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/list"})
	result, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("tools/list result = %#v", resp.Result)
	}
	defs, ok := result["tools"].([]toolDef)
	if !ok {
		t.Fatalf("tools = %#v", result["tools"])
	}
	var names []string
	for _, def := range defs {
		names = append(names, def.Name)
	}
	want := []string{"tavily-search", "tavily-search-images", "tavily-extract", "tavily-map", toolCrawl, toolCrawlConfirm, "tavily-research"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}
	if !strings.Contains(defs[5].Description, "approval") {
		t.Fatalf("confirm tool description does not explain approval: %q", defs[5].Description)
	}
}

func TestExistingToolsStillForward(t *testing.T) {
	tests := []struct {
		tool     string
		endpoint string
		args     map[string]any
	}{
		{tool: "tavily-search", endpoint: "/search", args: map[string]any{"query": "golang", "max_results": float64(3)}},
		{tool: "tavily-search-images", endpoint: "/images", args: map[string]any{
			"queries": []any{"kubernetes logo", "go gopher"}, "max_images": float64(5), "time_range": "year",
		}},
		{tool: "tavily-extract", endpoint: "/extract", args: map[string]any{"urls": []any{"https://example.com"}}},
		{tool: "tavily-map", endpoint: "/map", args: map[string]any{"url": "https://example.com"}},
		{tool: "tavily-research", endpoint: "/research", args: map[string]any{"input": "what is new in go"}},
	}
	for _, tc := range tests {
		t.Run(tc.tool, func(t *testing.T) {
			e := newTestEnv(t)
			if res := e.call(t, tc.tool, tc.args); e.isError(t, res) {
				t.Fatalf("%s failed: %s", tc.tool, contentText(t, res))
			}
			call := e.api.lastCall()
			if call.path != tc.endpoint {
				t.Fatalf("path = %q, want %q", call.path, tc.endpoint)
			}
			if !reflect.DeepEqual(call.body, tc.args) {
				t.Fatalf("body = %#v, want %#v", call.body, tc.args)
			}
		})
	}
}

func TestAPIFailureKeepsErrorBehaviour(t *testing.T) {
	e := newTestEnv(t)
	e.api.setResponse(http.StatusBadGateway, `{"detail":"upstream exploded"}`)
	resp := e.srv.dispatch(rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/call",
		Params: json.RawMessage(`{"name":"tavily-search","arguments":{"query":"x"}}`)})
	result, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("result = %#v", resp.Result)
	}
	if !resultIsError(t, result) {
		t.Fatal("API failure was not reported as an error")
	}
	if text := contentText(t, result); !strings.Contains(text, "api status 502") {
		t.Fatalf("error text = %q", text)
	}
}

func TestUnknownToolStillFails(t *testing.T) {
	e := newTestEnv(t)
	if _, err := e.callErr(t, "tavily-nope", map[string]any{}); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("error = %v", err)
	}
}

func TestServeStdioRoundTrip(t *testing.T) {
	e := newTestEnv(t)
	in := strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"tavily-crawl","arguments":{"url":"https://example.com","limit":5}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"tavily-crawl","arguments":{"url":"https://example.com","limit":500}}}`,
	}, "\n") + "\n")
	var out bytes.Buffer
	if err := e.srv.serveStdio(in, &out); err != nil {
		t.Fatalf("serveStdio: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("responses = %d, want 3:\n%s", len(lines), out.String())
	}
	var init struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &init); err != nil {
		t.Fatalf("decode initialize response: %v", err)
	}
	if init.Result["protocolVersion"] != "2024-11-05" {
		t.Fatalf("protocolVersion = %v", init.Result["protocolVersion"])
	}
	if got := e.api.callCount(); got != 1 {
		t.Fatalf("api calls = %d, want 1", got)
	}
	var large struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &large); err != nil {
		t.Fatalf("decode large crawl response: %v", err)
	}
	doc := contentJSON(t, large.Result)
	if doc["status"] != statusApprovalRequired {
		t.Fatalf("status = %v, want %s", doc["status"], statusApprovalRequired)
	}
}

// readAuditLines parses the JSONL audit log.
func readAuditLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read audit log: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("audit line is not JSON: %v (%s)", err, line)
		}
		out = append(out, rec)
	}
	return out
}
