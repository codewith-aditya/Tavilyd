package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/screenshot"
	"github.com/astralabs/tavilyd/internal/security"
)

// newScreenshotEnv builds the standard test environment and injects a capturer, so
// every decision the endpoint makes (auth, validation, caching, status mapping) is
// reachable without a browser. The guard mirrors production: same rules, same
// allowlist, which is why an allowlisted loopback literal is accepted below.
func newScreenshotEnv(t *testing.T, overrides map[string]string, capturer screenshot.Capturer) (*testEnv, *screenshot.FakeCapturer) {
	t.Helper()
	env := newTestEnv(t, overrides)
	env.srv.capturer = capturer
	guard := security.NewGuard(false, time.Second)
	if err := guard.SetAllowlist([]string{"127.0.0.1/32", "::1/128"}); err != nil {
		t.Fatalf("allowlist: %v", err)
	}
	env.srv.guard = guard
	fake, _ := capturer.(*screenshot.FakeCapturer)
	return env, fake
}

// decodeErrorBody asserts the failure used the Tavily JSON envelope and returns the
// message so a test can check it names the reason.
func decodeErrorBody(t *testing.T, body []byte) string {
	t.Helper()
	var out struct {
		Detail struct {
			Error     string `json:"error"`
			RequestID string `json:"request_id"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("error body is not the JSON envelope: %v (%s)", err, body)
	}
	if out.Detail.Error == "" {
		t.Fatalf("error envelope has no detail.error: %s", body)
	}
	return out.Detail.Error
}

func TestScreenshotValidation(t *testing.T) {
	env, fake := newScreenshotEnv(t, nil, screenshot.NewFakeCapturer())
	cases := []struct {
		name string
		body map[string]any
	}{
		{name: "missing url", body: map[string]any{}},
		{name: "blank url", body: map[string]any{"url": "   "}},
		{name: "bad scheme", body: map[string]any{"url": "ftp://example.com/x"}},
		{name: "not a url", body: map[string]any{"url": "not a url"}},
		{name: "no host", body: map[string]any{"url": "https://"}},
		{name: "width below range", body: map[string]any{"url": "https://example.com/", "width": screenshot.MinWidth - 1}},
		{name: "width above range", body: map[string]any{"url": "https://example.com/", "width": screenshot.MaxWidth + 1}},
		{name: "width negative", body: map[string]any{"url": "https://example.com/", "width": -640}},
		// The capturer would refuse these too; refusing them here saves a render and
		// turns a browser failure into the caller's 400.
		{name: "private ip", body: map[string]any{"url": "http://10.0.0.1/"}},
		{name: "rfc1918 172", body: map[string]any{"url": "http://172.16.4.2/"}},
		{name: "rfc1918 192", body: map[string]any{"url": "http://192.168.1.10:8080/"}},
		{name: "cloud metadata", body: map[string]any{"url": "http://169.254.169.254/latest/meta-data/"}},
		{name: "ipv6 unique local", body: map[string]any{"url": "http://[fd00::1]/"}},
		{name: "credentials", body: map[string]any{"url": "https://user:pass@example.com/"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := fake.Calls()
			res := env.post(t, "/screenshot", tc.body, testKey)
			if res.status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", res.status, res.body)
			}
			decodeErrorBody(t, res.body)
			if fake.Calls() != before {
				t.Fatalf("a rejected request reached the capturer (%d -> %d calls)", before, fake.Calls())
			}
		})
	}
}

// TestScreenshotAllowlistedLiteralIsAccepted is the other half of the pre-check:
// the guard's allowlist must still work, or an operator who allowlisted a private
// host for extraction would lose screenshots of it.
// TestScreenshotMalformedBody keeps the shared decode convention: a body that is
// not the schema at all is the same 422 every other endpoint answers, because the
// request never became a screenshot request.
func TestScreenshotMalformedBody(t *testing.T) {
	env, fake := newScreenshotEnv(t, nil, screenshot.NewFakeCapturer())
	res := env.post(t, "/screenshot", map[string]any{"url": 42}, testKey)
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (%s)", res.status, res.body)
	}
	decodeErrorBody(t, res.body)
	if fake.Calls() != 0 {
		t.Fatalf("capturer calls = %d, want 0", fake.Calls())
	}
}

func TestScreenshotAllowlistedLiteralIsAccepted(t *testing.T) {
	env, fake := newScreenshotEnv(t, nil, screenshot.NewFakeCapturer())
	res := env.post(t, "/screenshot", map[string]any{"url": "http://127.0.0.1:8080/health"}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 for an allowlisted literal (%s)", res.status, res.body)
	}
	if fake.Calls() != 1 {
		t.Fatalf("capturer calls = %d, want 1", fake.Calls())
	}
}

func TestScreenshotReturnsPNGAndCachesIt(t *testing.T) {
	env, fake := newScreenshotEnv(t, nil, screenshot.NewFakeCapturer())
	const raw = "https://example.com/pricing"

	first := env.post(t, "/screenshot", map[string]any{"url": raw}, testKey)
	if first.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", first.status, first.body)
	}
	if got := first.header.Get("Content-Type"); got != "image/png" {
		t.Fatalf("Content-Type = %q, want image/png", got)
	}
	if got := first.header.Get("Content-Length"); got != strconv.Itoa(len(first.body)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(first.body))
	}
	if got := first.header.Get("X-Screenshot-URL"); got != raw {
		t.Fatalf("X-Screenshot-URL = %q, want %q", got, raw)
	}
	if got := first.header.Get("X-Screenshot-Cached"); got != "" {
		t.Fatalf("X-Screenshot-Cached = %q on a fresh render, want it absent", got)
	}
	if !screenshot.IsPNG(first.body) {
		t.Fatalf("body is %d bytes and not a png", len(first.body))
	}
	if fake.Calls() != 1 {
		t.Fatalf("capturer calls = %d, want 1", fake.Calls())
	}
	if want := (screenshot.Request{URL: raw, Width: screenshot.DefaultWidth}); fake.LastRequest() != want {
		t.Fatalf("capturer saw %+v, want %+v (default width applied before capture)", fake.LastRequest(), want)
	}

	second := env.post(t, "/screenshot", map[string]any{"url": raw}, testKey)
	if second.status != http.StatusOK {
		t.Fatalf("cache hit status = %d, want 200 (%s)", second.status, second.body)
	}
	if got := second.header.Get("X-Screenshot-Cached"); got != "true" {
		t.Fatalf("X-Screenshot-Cached = %q on a cache hit, want true", got)
	}
	if string(second.body) != string(first.body) {
		t.Fatal("the cache returned different bytes for the same request")
	}
	if fake.Calls() != 1 {
		t.Fatalf("capturer calls = %d after a cache hit, want 1", fake.Calls())
	}

	// A different width is a different picture: it must not be served from the
	// entry the default width created.
	third := env.post(t, "/screenshot", map[string]any{"url": raw, "width": 640, "full_page": true}, testKey)
	if third.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", third.status, third.body)
	}
	if got := third.header.Get("X-Screenshot-Cached"); got != "" {
		t.Fatalf("X-Screenshot-Cached = %q for a different width, want it absent", got)
	}
	if fake.Calls() != 2 {
		t.Fatalf("capturer calls = %d, want 2 after a new key", fake.Calls())
	}
	if last := fake.LastRequest(); last.Width != 640 || !last.FullPage {
		t.Fatalf("capturer saw %+v, want width 640 and full_page", last)
	}
}

func TestScreenshotZeroTTLDisablesCaching(t *testing.T) {
	env, fake := newScreenshotEnv(t, map[string]string{"SCREENSHOT_TTL": "0"}, screenshot.NewFakeCapturer())
	for i := 0; i < 2; i++ {
		res := env.post(t, "/screenshot", map[string]any{"url": "https://example.com/"}, testKey)
		if res.status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", res.status, res.body)
		}
		if got := res.header.Get("X-Screenshot-Cached"); got != "" {
			t.Fatalf("X-Screenshot-Cached = %q with caching disabled", got)
		}
	}
	if fake.Calls() != 2 {
		t.Fatalf("capturer calls = %d, want 2 with SCREENSHOT_TTL=0", fake.Calls())
	}
}

func TestScreenshotDisabled(t *testing.T) {
	env, fake := newScreenshotEnv(t, map[string]string{"SCREENSHOT_ENABLED": "off"}, screenshot.NewFakeCapturer())
	res := env.post(t, "/screenshot", map[string]any{"url": "https://example.com/"}, testKey)
	if res.status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", res.status, res.body)
	}
	decodeErrorBody(t, res.body)
	if fake.Calls() != 0 {
		t.Fatalf("capturer calls = %d, want 0 when the feature is off", fake.Calls())
	}
}

// TestScreenshotWithoutCapturer covers the deployment that enabled the feature but
// has no BROWSER_URL: the route exists and says so instead of 404-ing or hanging.
func TestScreenshotWithoutCapturer(t *testing.T) {
	env, _ := newScreenshotEnv(t, nil, screenshot.NewFakeCapturer())
	env.srv.capturer = nil
	res := env.post(t, "/screenshot", map[string]any{"url": "https://example.com/"}, testKey)
	if res.status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", res.status, res.body)
	}
	if msg := decodeErrorBody(t, res.body); msg != errScreenshotUnavailable.Message {
		t.Fatalf("message = %q, want %q", msg, errScreenshotUnavailable.Message)
	}
}

func TestScreenshotCapturerError(t *testing.T) {
	env, fake := newScreenshotEnv(t, nil, screenshot.NewFakeCapturer())
	fake.SetError(errors.New("browser render: navigate: net::ERR_NAME_NOT_RESOLVED"))
	res := env.post(t, "/screenshot", map[string]any{"url": "https://nonexistent.example/"}, testKey)
	if res.status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (%s)", res.status, res.body)
	}
	if msg := decodeErrorBody(t, res.body); msg == "" {
		t.Fatal("502 envelope has no message")
	}
	// The failure must not have been cached: a retry has to render again.
	fake.SetError(nil)
	retry := env.post(t, "/screenshot", map[string]any{"url": "https://nonexistent.example/"}, testKey)
	if retry.status != http.StatusOK {
		t.Fatalf("retry status = %d, want 200 (%s)", retry.status, retry.body)
	}
	if got := retry.header.Get("X-Screenshot-Cached"); got != "" {
		t.Fatalf("a failed render was cached: X-Screenshot-Cached = %q", got)
	}
}

func TestScreenshotCapturerBlockedRedirect(t *testing.T) {
	env, fake := newScreenshotEnv(t, nil, screenshot.NewFakeCapturer())
	// The URL passed validation but a redirect hop landed somewhere the guard
	// refuses: that is still the caller's input, so it is a 400, not a 502.
	fake.SetError(fmt.Errorf("screenshot: %w: 10.0.0.9 (address range 10.0.0.0/8)", security.ErrBlockedAddress))
	res := env.post(t, "/screenshot", map[string]any{"url": "https://example.com/"}, testKey)
	if res.status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", res.status, res.body)
	}
	if msg := decodeErrorBody(t, res.body); msg != "URL blocked by security policy" {
		t.Fatalf("message = %q, want the generic blocked message", msg)
	}
}

func TestScreenshotCapturerTimeout(t *testing.T) {
	env, fake := newScreenshotEnv(t, nil, screenshot.NewFakeCapturer())
	fake.SetError(fmt.Errorf("screenshot: render: %w", context.DeadlineExceeded))
	res := env.post(t, "/screenshot", map[string]any{"url": "https://slow.example/"}, testKey)
	if res.status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (%s)", res.status, res.body)
	}
	if msg := decodeErrorBody(t, res.body); msg == "" || !strings.Contains(msg, "timed out") {
		t.Fatalf("message = %q, want it to name the timeout", msg)
	}
}

func TestScreenshotRequiresAuth(t *testing.T) {
	env, fake := newScreenshotEnv(t, nil, screenshot.NewFakeCapturer())
	body := map[string]any{"url": "https://example.com/"}
	if res := env.post(t, "/screenshot", body, ""); res.status != http.StatusUnauthorized {
		t.Fatalf("missing key status = %d, want 401 (%s)", res.status, res.body)
	}
	if res := env.post(t, "/screenshot", body, "wrong-key"); res.status != http.StatusUnauthorized {
		t.Fatalf("wrong key status = %d, want 401 (%s)", res.status, res.body)
	}
	// The legacy body key is honoured here exactly as it is on /search.
	if res := env.post(t, "/screenshot", map[string]any{"url": "https://example.com/", "api_key": testKey}, ""); res.status != http.StatusOK {
		t.Fatalf("body api_key status = %d, want 200 (%s)", res.status, res.body)
	}
	if fake.Calls() != 1 {
		t.Fatalf("capturer calls = %d, want 1 (only the authenticated request)", fake.Calls())
	}
}
