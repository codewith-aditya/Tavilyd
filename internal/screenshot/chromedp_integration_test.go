package screenshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/security"
)

// TestChromedpCaptureIntegration drives a real Chromium through the whole capture
// path: guard, tab, interception, viewport emulation, idle wait and both render
// modes.
//
// It is an external-service test, not a logic test: everything the capturer decides
// (validation, SSRF, size cap, request shaping) is covered offline by the fake
// capturer and the guard tests. What can only be checked against a browser is that
// the CDP wiring works on a real renderer — including that a redirect is refused
// when it lands on a blocked address. So it skips loudly when BROWSER_URL is unset
// or answers nowhere:
//
//	BROWSER_URL=ws://127.0.0.1:9222 go test ./internal/screenshot -run Integration -v
//
// The fixture page is served from this process, which Chromium can only reach when
// it runs on the same host. When the browser is in a container, point
// SCREENSHOT_TEST_URL at a page it can load: the plain captures still run, and the
// fixture-specific redirect assertions are skipped.
func TestChromedpCaptureIntegration(t *testing.T) {
	rawURL := strings.TrimSpace(os.Getenv("BROWSER_URL"))
	if rawURL == "" {
		t.Skip("BROWSER_URL is not set: this test needs a running Chromium (external service); the capturer logic is covered offline")
	}
	if err := probeDevtools(rawURL); err != nil {
		t.Skipf("BROWSER_URL=%s does not answer (%v): this test needs a running Chromium (external service)", rawURL, err)
	}

	server := httptest.NewServer(fixtureHandler())
	defer server.Close()
	seed := strings.TrimSpace(os.Getenv("SCREENSHOT_TEST_URL"))
	local := seed == ""
	if local {
		seed = server.URL + "/"
	}

	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()

	// The fixture lives on loopback, so this guard allows private addresses. It is
	// the production rule minus that flag; the flag itself is covered by security's
	// own tests and by TestCaptureRefusesBeforeDialing.
	open, err := NewChromedp(parent, ChromedpConfig{
		URL: rawURL, Guard: security.NewGuard(true, 2*time.Second),
		Timeout: 30 * time.Second, MaxBytes: 8 << 20,
	})
	if err != nil {
		t.Fatalf("NewChromedp: %v", err)
	}
	defer open.Close()

	viewport, err := open.Capture(context.Background(), Request{URL: seed, Width: 640})
	if err != nil {
		t.Fatalf("Capture viewport: %v", err)
	}
	if !IsPNG(viewport) {
		t.Fatalf("viewport capture is %d bytes and not a png", len(viewport))
	}
	vcfg, err := png.DecodeConfig(bytes.NewReader(viewport))
	if err != nil {
		t.Fatalf("decode viewport png: %v", err)
	}
	if vcfg.Width != 640 {
		t.Fatalf("viewport width = %d, want 640 (the emulated viewport)", vcfg.Width)
	}
	if vcfg.Height != viewportHeight {
		t.Fatalf("viewport height = %d, want %d (the emulated frame)", vcfg.Height, viewportHeight)
	}

	full, err := open.Capture(context.Background(), Request{URL: seed, Width: 640, FullPage: true})
	if err != nil {
		t.Fatalf("Capture full page: %v", err)
	}
	fcfg, err := png.DecodeConfig(bytes.NewReader(full))
	if err != nil {
		t.Fatalf("decode full page png: %v", err)
	}
	// A page taller than the viewport has a scrollbar, and a capture beyond the
	// viewport measures the content box: up to one scrollbar narrower than asked.
	if fcfg.Width > 640 || fcfg.Width < 640-32 {
		t.Fatalf("full page width = %d, want 640 or a scrollbar less", fcfg.Width)
	}
	if fcfg.Height <= vcfg.Height {
		t.Fatalf("full page height = %d, viewport height = %d: the full page must be taller than one screen", fcfg.Height, vcfg.Height)
	}

	if !local {
		t.Skip("SCREENSHOT_TEST_URL is set: the fixture-specific redirect assertions do not apply")
	}

	// Following a redirect to the same fixture proves the interceptor continues the
	// hop instead of leaving it paused until the render times out.
	if _, err := open.Capture(context.Background(), Request{URL: server.URL + "/redirect", Width: 800}); err != nil {
		t.Fatalf("Capture through a redirect: %v", err)
	}

	// This guard allows only the fixture host, so a redirect onto the metadata
	// address must be refused at the network layer. A capture that only checked the
	// first URL would happily fetch it.
	narrow, err := NewChromedp(parent, ChromedpConfig{
		URL: rawURL, Guard: security.NewGuard(false, 2*time.Second),
		Timeout: 30 * time.Second, MaxBytes: 8 << 20,
	})
	if err != nil {
		t.Fatalf("NewChromedp: %v", err)
	}
	defer narrow.Close()
	if err := narrow.guard.SetAllowlist([]string{"127.0.0.1"}); err != nil {
		t.Fatalf("allowlist: %v", err)
	}
	if _, err := narrow.Capture(context.Background(), Request{URL: server.URL + "/redirect-metadata", Width: 640}); !errors.Is(err, security.ErrBlockedAddress) {
		t.Fatalf("Capture through a redirect to a blocked address: error = %v, want ErrBlockedAddress", err)
	}
}

// fixtureHandler serves a page taller than one viewport, with a CSS background so a
// capture that blocked images would still be a valid PNG and pass unnoticed.
func fixtureHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, fixturePage)
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/", http.StatusFound)
	})
	// The cloud metadata endpoint, as a (blocked) redirect target.
	mux.HandleFunc("/redirect-metadata", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	})
	return mux
}

const fixturePage = `<!doctype html><html><head><title>Screenshot IT</title>
<style>
  body { margin: 0; font-family: sans-serif; }
  #hero { height: 400px; background: linear-gradient(#1e90ff, #ff4500); }
  section { height: 300px; padding: 24px; }
</style></head><body>
<div id="hero"><h1>Rendered by Chromium</h1></div>
<section><p>First section.</p></section>
<section><p>Second section.</p></section>
<section><p>Third section.</p></section>
</body></html>`

// probeDevtools checks the browser's DevTools HTTP endpoint the same way the
// extractor's health check does, so a dead browser skips instead of failing:
// chromedp dials lazily, so the error would otherwise surface mid-test.
func probeDevtools(rawURL string) error {
	endpoint := devtoolsEndpoint(rawURL)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/json/version", nil)
	if err != nil {
		return err
	}
	// Chrome's DevTools server rejects a Host that is not an IP or localhost.
	req.Host = "localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<14))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("devtools status %d", resp.StatusCode)
	}
	return nil
}

// devtoolsEndpoint converts ws(s)://host:port/path to http(s)://host:port, the
// form the DevTools HTTP API answers on.
func devtoolsEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	scheme := "http"
	if u.Scheme == "wss" || u.Scheme == "https" {
		scheme = "https"
	}
	return scheme + "://" + u.Host
}
