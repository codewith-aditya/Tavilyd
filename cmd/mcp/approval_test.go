package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// encodeSegment base64url-encodes a token segment without padding.
func encodeSegment(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// decodeSegment base64url-decodes a token segment without padding.
func decodeSegment(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

// tamperSignature flips one character inside the signature segment.
func tamperSignature(t *testing.T, token string) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(parts[2]) < 8 {
		t.Fatalf("unexpected token shape: %q", token)
	}
	sig := []byte(parts[2])
	if sig[5] == 'A' {
		sig[5] = 'B'
	} else {
		sig[5] = 'A'
	}
	return parts[0] + "." + parts[1] + "." + string(sig)
}

func newTestManager(t *testing.T, clock *testClock, secret string) *approvalManager {
	t.Helper()
	raw, ephemeral, err := approvalSecret(secret)
	if err != nil {
		t.Fatalf("approvalSecret: %v", err)
	}
	if secret != "" && ephemeral {
		t.Fatal("operator supplied secret must not be ephemeral")
	}
	return newApprovalManager(raw, defaultApprovalLimit, clock.time)
}

func TestApprovalTokenRoundTrip(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, testSecret)

	args := map[string]any{"url": "https://example.com", "limit": float64(120), "max_depth": float64(3), "instructions": "api only"}
	token, tokenID, expires, err := m.issue(toolCrawl, args, 120, 3)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if !strings.HasPrefix(token, approvalTokenPrefix+".") {
		t.Fatalf("token = %q", token)
	}
	if len(strings.Split(token, ".")) != 3 {
		t.Fatalf("token = %q, want three segments", token)
	}
	if want := clock.time().Add(approvalTTL); !expires.Equal(want) {
		t.Fatalf("expires = %s, want %s", expires, want)
	}
	if tokenID == "" || len(tokenID) != 16 {
		t.Fatalf("token id = %q", tokenID)
	}

	claims, err := m.verify(token)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claims.tokenID() != tokenID {
		t.Fatalf("claim token id = %q, want %q", claims.tokenID(), tokenID)
	}
	if claims.Nonce == "" || claims.tokenID() != claims.Nonce[:16] {
		t.Fatalf("nonce = %q", claims.Nonce)
	}
	if claims.Tool != toolCrawl {
		t.Fatalf("token tool = %q", claims.Tool)
	}
	if !reflect.DeepEqual(claims.argsMap(), args) {
		t.Fatalf("approved args = %#v, want %#v", claims.argsMap(), args)
	}
	if claims.Limit != 120 || claims.MaxDepth != 3 {
		t.Fatalf("limits = %d/%d", claims.Limit, claims.MaxDepth)
	}
	if !claims.expiresAt().Equal(expires) {
		t.Fatalf("claim expiry = %s, want %s", claims.expiresAt(), expires)
	}

	// Every token carries a fresh nonce, so two approvals cannot collide.
	other, otherID, _, err := m.issue(toolCrawl, args, 120, 3)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if other == token || otherID == tokenID {
		t.Fatalf("second token reused the first: %q %q", other, otherID)
	}
}

func TestApprovalTokenRejectsWrongSecret(t *testing.T) {
	clock := newTestClock()
	issuer := newTestManager(t, clock, testSecret)
	other := newTestManager(t, clock, "another-secret-that-is-long-enough")

	token, _, _, err := issuer.issue(toolCrawl, map[string]any{"url": "https://example.com"}, 100, 1)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	_, err = other.verify(token)
	if err == nil {
		t.Fatal("token verified with the wrong secret")
	}
	if got := approvalReason(err); got != reasonInvalidSignature {
		t.Fatalf("reason = %q, want %s", got, reasonInvalidSignature)
	}
}

func TestApprovalTokenBindsArguments(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, testSecret)

	// A payload whose arguments were swapped but whose signature is genuine can
	// only happen if the digest check is missing, so exercise it directly.
	original := map[string]any{"url": "https://example.com", "limit": float64(100)}
	canonical, err := canonicalArgsFromMap(original)
	if err != nil {
		t.Fatalf("canonical args: %v", err)
	}
	claims := approvalClaims{
		Version:   approvalTokenVersion,
		Tool:      toolCrawl,
		Nonce:     "00112233445566778899aabbccddeeff",
		IssuedAt:  clock.time().Unix(),
		ExpiresAt: clock.time().Add(approvalTTL).Unix(),
		Limit:     100,
		MaxDepth:  1,
		ArgsHash:  sha256Hex(canonical),
		Args:      json.RawMessage(`{"url":"https://attacker.example","limit":1000}`),
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	body := encodeSegment(payload)
	forged := approvalTokenPrefix + "." + body + "." + encodeSegment(m.mac(body))

	_, err = m.verify(forged)
	if err == nil {
		t.Fatal("token with mismatched arguments verified")
	}
	if got := approvalReason(err); got != reasonInvalidPayload {
		t.Fatalf("reason = %q, want %s", got, reasonInvalidPayload)
	}
}

func TestApprovalTokenExpiry(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, testSecret)
	token, _, expires, err := m.issue(toolCrawl, map[string]any{"url": "https://example.com"}, 100, 1)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	clock.advance(approvalTTL - time.Second)
	if _, err := m.verify(token); err != nil {
		t.Fatalf("token expired early: %v", err)
	}
	clock.advance(time.Second)
	if _, err := m.verify(token); err == nil {
		t.Fatal("token verified at its expiry instant")
	} else if got := approvalReason(err); got != reasonExpiredToken {
		t.Fatalf("reason = %q, want %s", got, reasonExpiredToken)
	}
	// The error names the deadline without leaking the token.
	_, err = m.verify(token)
	if err == nil || !strings.Contains(err.Error(), expires.Format(time.RFC3339)) {
		t.Fatalf("expiry message = %v", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatal("expiry error leaked the token")
	}
}

func TestApprovalRedeemIsSingleUse(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, testSecret)
	token, _, expires, err := m.issue(toolCrawl, map[string]any{"url": "https://example.com"}, 100, 1)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	claims, err := m.verify(token)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !m.redeem(claims.Nonce, expires) {
		t.Fatal("first redemption failed")
	}
	if m.redeem(claims.Nonce, expires) {
		t.Fatal("token was redeemed twice")
	}

	// The store is pruned by expiry, so it cannot grow without bound.
	clock.advance(approvalTTL * 2)
	second, _, secondExpiry, err := m.issue(toolCrawl, map[string]any{"url": "https://example.com"}, 100, 1)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	secondClaims, err := m.verify(second)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !m.redeem(secondClaims.Nonce, secondExpiry) {
		t.Fatal("fresh token was rejected")
	}
	m.mu.Lock()
	size := len(m.redeemed)
	m.mu.Unlock()
	if size != 1 {
		t.Fatalf("redeemed store size = %d, want 1 (expired entries pruned)", size)
	}
}

func TestApprovalSecret(t *testing.T) {
	if _, ephemeral, err := approvalSecret(""); err != nil || !ephemeral {
		t.Fatalf("empty secret: ephemeral=%v err=%v, want an ephemeral secret", ephemeral, err)
	}
	a, _, err := approvalSecret("")
	if err != nil {
		t.Fatalf("approvalSecret: %v", err)
	}
	b, _, err := approvalSecret("")
	if err != nil {
		t.Fatalf("approvalSecret: %v", err)
	}
	if len(a) != 32 {
		t.Fatalf("ephemeral secret length = %d, want 32 bytes", len(a))
	}
	if string(a) == string(b) {
		t.Fatal("two ephemeral secrets are identical")
	}
	if _, _, err := approvalSecret("short"); err == nil {
		t.Fatal("short operator secret was accepted")
	}
	secret, ephemeral, err := approvalSecret(testSecret)
	if err != nil || ephemeral {
		t.Fatalf("operator secret: ephemeral=%v err=%v", ephemeral, err)
	}
	if string(secret) != testSecret {
		t.Fatal("operator secret was not used verbatim")
	}
}

func TestEvaluateCrawlPolicy(t *testing.T) {
	tests := []struct {
		name          string
		args          map[string]any
		approvalLimit int
		wantLimit     int
		wantDepth     int
		wantApproval  bool
		wantReason    string
		wantErr       string
	}{
		{
			name:      "api defaults exceed the default limit",
			args:      map[string]any{"url": "https://example.com"},
			wantLimit: crawlDefaultLimit, wantDepth: crawlDefaultDepth,
			wantApproval: true,
			wantReason:   "default limit 50 exceeds the 25-page approval limit",
		},
		{
			name:      "small crawl with explicit values",
			args:      map[string]any{"url": "https://example.com", "limit": float64(4), "max_depth": float64(2)},
			wantLimit: 4, wantDepth: 2,
		},
		{
			name:      "limit exactly at the threshold",
			args:      map[string]any{"url": "https://example.com", "limit": float64(25)},
			wantLimit: 25, wantDepth: 1,
		},
		{
			name:      "one page above the threshold",
			args:      map[string]any{"url": "https://example.com", "limit": float64(26)},
			wantLimit: 26, wantDepth: 1,
			wantApproval: true,
			wantReason:   "limit 26 exceeds the 25-page approval limit",
		},
		{
			name:      "depth above the auto-approved depth",
			args:      map[string]any{"url": "https://example.com", "limit": float64(3), "max_depth": float64(3)},
			wantLimit: 3, wantDepth: 3,
			wantApproval: true,
			wantReason:   "max_depth 3 exceeds the auto-approved depth 2",
		},
		{
			name:      "go integers are accepted",
			args:      map[string]any{"url": "https://example.com", "limit": 7, "max_depth": 1},
			wantLimit: 7, wantDepth: 1,
		},
		{
			name:      "json numbers are accepted",
			args:      map[string]any{"url": "https://example.com", "limit": json.Number("8"), "max_depth": json.Number("2")},
			wantLimit: 8, wantDepth: 2,
		},
		{
			name:      "zero limit gates everything",
			args:      map[string]any{"url": "https://example.com", "limit": float64(1)},
			wantLimit: 1, wantDepth: 1,
			wantApproval: true,
			wantReason:   "limit 1 exceeds the 0-page approval limit",
		},
		{
			name:    "string limit",
			args:    map[string]any{"url": "https://example.com", "limit": "60"},
			wantErr: "limit must be an integer",
		},
		{
			name:    "fractional limit",
			args:    map[string]any{"url": "https://example.com", "limit": float64(1.5)},
			wantErr: "limit must be an integer",
		},
		{
			name:    "negative depth",
			args:    map[string]any{"url": "https://example.com", "max_depth": float64(-1)},
			wantErr: "max_depth must be a positive integer",
		},
		{
			name:    "absurd depth",
			args:    map[string]any{"url": "https://example.com", "max_depth": float64(1e12)},
			wantErr: "max_depth must be a positive integer",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			limit := tc.approvalLimit
			if limit == 0 && tc.name != "zero limit gates everything" {
				limit = defaultApprovalLimit
			}
			policy, err := evaluateCrawlPolicy(tc.args, limit)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("evaluateCrawlPolicy: %v", err)
			}
			if policy.limit != tc.wantLimit || policy.depth != tc.wantDepth {
				t.Fatalf("limit/depth = %d/%d, want %d/%d", policy.limit, policy.depth, tc.wantLimit, tc.wantDepth)
			}
			if policy.needsApproval != tc.wantApproval {
				t.Fatalf("needsApproval = %v, want %v (reason %q)", policy.needsApproval, tc.wantApproval, policy.reason)
			}
			if tc.wantReason != "" && policy.reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", policy.reason, tc.wantReason)
			}
			if !tc.wantApproval && policy.reason != "" {
				t.Fatalf("reason = %q, want empty for an auto-approved crawl", policy.reason)
			}
		})
	}
}

func TestRedactArgs(t *testing.T) {
	args := map[string]any{
		"url":       "https://example.com",
		"api_key":   "sk-should-not-be-logged",
		"limit":     float64(100),
		"nested":    map[string]any{"authorization": "Bearer nope", "keep": "yes"},
		"list":      []any{map[string]any{"secret": "nope2"}, "plain"},
		"max_depth": float64(3),
	}
	redacted := redactArgs(args)
	if redacted["api_key"] != "[redacted]" {
		t.Fatalf("api_key = %v", redacted["api_key"])
	}
	if redacted["url"] != "https://example.com" || redacted["limit"] != float64(100) {
		t.Fatalf("non-sensitive args were changed: %#v", redacted)
	}
	nested, ok := redacted["nested"].(map[string]any)
	if !ok || nested["authorization"] != "[redacted]" || nested["keep"] != "yes" {
		t.Fatalf("nested map = %#v", redacted["nested"])
	}
	list, ok := redacted["list"].([]any)
	if !ok || len(list) != 2 {
		t.Fatalf("list = %#v", redacted["list"])
	}
	if item, ok := list[0].(map[string]any); !ok || item["secret"] != "[redacted]" {
		t.Fatalf("nested list item = %#v", list[0])
	}
	// The original map is untouched: it is what gets forwarded to the API.
	if args["api_key"] != "sk-should-not-be-logged" {
		t.Fatal("redaction mutated the caller's arguments")
	}
	if got := redactArgs(nil); got != nil {
		t.Fatalf("redactArgs(nil) = %#v", got)
	}
}

func TestSameArgs(t *testing.T) {
	canonical, err := canonicalArgsFromMap(map[string]any{"url": "https://example.com", "limit": float64(100)})
	if err != nil {
		t.Fatalf("canonical: %v", err)
	}
	if !sameArgs(map[string]any{"limit": float64(100), "url": "https://example.com"}, canonical) {
		t.Fatal("argument order should not matter")
	}
	if sameArgs(map[string]any{"url": "https://example.com", "limit": float64(101)}, canonical) {
		t.Fatal("a changed limit was accepted")
	}
	if sameArgs(map[string]any{"url": "https://example.com"}, canonical) {
		t.Fatal("a dropped limit was accepted")
	}
}

func TestCanonicalArgsIsStable(t *testing.T) {
	a, err := canonicalArgs([]byte(`{"b":2,"a":1,"nested":{"y":true,"x":null}}`))
	if err != nil {
		t.Fatalf("canonicalArgs: %v", err)
	}
	b, err := canonicalArgs([]byte(`{"nested":{"x":null,"y":true},"a":1,"b":2}`))
	if err != nil {
		t.Fatalf("canonicalArgs: %v", err)
	}
	if string(a) != string(b) {
		t.Fatalf("canonical forms differ:\n%s\n%s", a, b)
	}
	if _, err := canonicalArgs([]byte(`[1,2,3]`)); err == nil {
		t.Fatal("non-object arguments were accepted")
	}
	if _, err := canonicalArgs([]byte(`{`)); err == nil {
		t.Fatal("invalid JSON was accepted")
	}
}

func TestAuditLoggerWritesJSONLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	logger, err := newAuditLogger(path)
	if err != nil {
		t.Fatalf("newAuditLogger: %v", err)
	}
	if !logger.enabled() {
		t.Fatal("logger is disabled")
	}
	clock := newTestClock()
	logger.now = clock.time
	logger.log(auditRecord{Event: auditRequested, Tool: toolCrawl, Outcome: statusApprovalRequired, TokenID: "abc", Args: map[string]any{"url": "https://example.com"}})
	clock.advance(time.Second)
	logger.log(auditRecord{Event: auditExecuted, Tool: toolCrawlConfirm, Outcome: "ok", APIStatus: 200})

	lines := readAuditLines(t, path)
	if len(lines) != 2 {
		t.Fatalf("audit lines = %d, want 2", len(lines))
	}
	if lines[0]["timestamp"] != clock.time().Add(-time.Second).Format(time.RFC3339Nano) {
		t.Fatalf("timestamp = %v", lines[0]["timestamp"])
	}
	if lines[0]["event"] != auditRequested || lines[0]["tool"] != toolCrawl {
		t.Fatalf("first line = %#v", lines[0])
	}
	if lines[1]["api_status"] != float64(200) || lines[1]["outcome"] != "ok" {
		t.Fatalf("second line = %#v", lines[1])
	}

	// Log rotation is transparent: the file is reopened for every event.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove audit log: %v", err)
	}
	logger.log(auditRecord{Event: auditApproved, Tool: toolCrawlConfirm, Outcome: "approved"})
	if lines := readAuditLines(t, path); len(lines) != 1 {
		t.Fatalf("reopened audit lines = %d, want 1", len(lines))
	}
}

func TestAuditLoggerDisabled(t *testing.T) {
	logger, err := newAuditLogger("  ")
	if err != nil {
		t.Fatalf("newAuditLogger: %v", err)
	}
	if logger.enabled() {
		t.Fatal("blank path enabled auditing")
	}
	logger.log(auditRecord{Event: auditRequested})
	var nilLogger *auditLogger
	if nilLogger.enabled() {
		t.Fatal("nil logger reports enabled")
	}
	nilLogger.log(auditRecord{Event: auditRequested})
}

func TestConfigFromEnv(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, key := range []string{
			"MCP_API_URL", "MCP_API_KEY", "TAVILYD_MCP_CRAWL_APPROVAL_LIMIT",
			"TAVILYD_MCP_APPROVAL_SECRET", "TAVILYD_MCP_AUDIT_LOG",
		} {
			t.Setenv(key, "")
		}
	}

	t.Run("defaults", func(t *testing.T) {
		clearEnv(t)
		cfg, err := configFromEnv()
		if err != nil {
			t.Fatalf("configFromEnv: %v", err)
		}
		if cfg.APIURL != defaultAPIURL {
			t.Fatalf("api url = %q", cfg.APIURL)
		}
		if cfg.ApprovalLimit != defaultApprovalLimit {
			t.Fatalf("approval limit = %d, want %d", cfg.ApprovalLimit, defaultApprovalLimit)
		}
		if cfg.ApprovalSecret != "" || cfg.AuditLogPath != "" {
			t.Fatalf("unexpected secret/audit defaults: %#v", cfg)
		}
	})

	t.Run("all set", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("MCP_API_URL", "http://127.0.0.1:9999")
		t.Setenv("MCP_API_KEY", "key-123")
		t.Setenv("TAVILYD_MCP_CRAWL_APPROVAL_LIMIT", "10")
		t.Setenv("TAVILYD_MCP_APPROVAL_SECRET", testSecret)
		t.Setenv("TAVILYD_MCP_AUDIT_LOG", "/tmp/audit.jsonl")
		cfg, err := configFromEnv()
		if err != nil {
			t.Fatalf("configFromEnv: %v", err)
		}
		if cfg.APIURL != "http://127.0.0.1:9999" || cfg.APIKey != "key-123" {
			t.Fatalf("api config = %#v", cfg)
		}
		if cfg.ApprovalLimit != 10 {
			t.Fatalf("approval limit = %d, want 10", cfg.ApprovalLimit)
		}
		if cfg.ApprovalSecret != testSecret {
			t.Fatal("approval secret was not read")
		}
		if cfg.AuditLogPath != "/tmp/audit.jsonl" {
			t.Fatalf("audit path = %q", cfg.AuditLogPath)
		}
	})

	t.Run("zero is valid", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("TAVILYD_MCP_CRAWL_APPROVAL_LIMIT", "0")
		cfg, err := configFromEnv()
		if err != nil {
			t.Fatalf("configFromEnv: %v", err)
		}
		if cfg.ApprovalLimit != 0 {
			t.Fatalf("approval limit = %d, want 0", cfg.ApprovalLimit)
		}
	})

	for _, bad := range []string{"abc", "-1", "1.5"} {
		t.Run("invalid limit "+bad, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("TAVILYD_MCP_CRAWL_APPROVAL_LIMIT", bad)
			if _, err := configFromEnv(); err == nil || !strings.Contains(err.Error(), "TAVILYD_MCP_CRAWL_APPROVAL_LIMIT") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestNewServerSecretHandling(t *testing.T) {
	cfg := serverConfig{APIURL: "http://127.0.0.1:1", ApprovalLimit: defaultApprovalLimit, Client: nil}
	srv, err := newServer(cfg)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	if !srv.ephemeralApproval {
		t.Fatal("an unset secret must be ephemeral")
	}
	if len(srv.approval.secret) != 32 {
		t.Fatalf("ephemeral secret length = %d", len(srv.approval.secret))
	}
	other, err := newServer(cfg)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	if string(other.approval.secret) == string(srv.approval.secret) {
		t.Fatal("two processes share an ephemeral secret")
	}

	if _, err := newServer(serverConfig{ApprovalLimit: defaultApprovalLimit, ApprovalSecret: "too-short"}); err == nil {
		t.Fatal("a short approval secret was accepted")
	}
	if _, err := newServer(serverConfig{ApprovalLimit: -1, ApprovalSecret: testSecret}); err == nil {
		t.Fatal("a negative approval limit was accepted")
	}

	withSecret, err := newServer(serverConfig{ApprovalLimit: defaultApprovalLimit, ApprovalSecret: testSecret})
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	if withSecret.ephemeralApproval {
		t.Fatal("an operator secret must not be ephemeral")
	}
	if string(withSecret.approval.secret) != testSecret {
		t.Fatal("operator secret was not used")
	}
}
