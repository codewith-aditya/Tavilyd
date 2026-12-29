package browse

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/security"
)

// TestChromedpSessionIntegration drives a real Chromium through the whole stack:
// runner, policy, guard, tab, snapshot and screenshot.
//
// It is an external-service test, not a logic test. Everything the runtime
// decides is covered offline by the FakeSession tests; what can only be checked
// against a browser is that the CDP wiring (interception, form guard, idle wait,
// snapshot) works on a real renderer. So it skips loudly whenever BROWSER_URL is
// unset or answers nowhere, and it never fails because a sandbox has no Chromium:
//
//	BROWSER_URL=ws://127.0.0.1:9222 go test ./internal/browse -run Integration -v
//
// The fixture page is served from this process, which Chromium can only reach when
// it runs on the same host. If it runs in a container (docker compose), point
// BROWSE_TEST_URL at a page the browser can load and the test uses that instead,
// minus the click and form assertions.
func TestChromedpSessionIntegration(t *testing.T) {
	rawURL := strings.TrimSpace(os.Getenv("BROWSER_URL"))
	if rawURL == "" {
		t.Skip("BROWSER_URL is not set: this test needs a running Chromium (external service); the runtime logic is covered offline by the FakeSession tests")
	}

	const page = `<!doctype html><html><head><title>Browse IT</title></head><body>
<h1>Integration</h1>
<p id="body-text">Rendered by Chromium.</p>
<a id="next" href="/second">next page</a>
<form action="/submitted" method="post"><input name="q"><button id="submit" type="submit">send</button></form>
</body></html>`
	mux := http.NewServeMux()
	// baseURL is filled in once the server is listening; the /attempt handler
	// only reads it when a request arrives.
	var baseURL string
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, page)
	})
	mux.HandleFunc("/second", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Second</title></head><body><p id="body-text">Second page.</p></body></html>`)
	})
	mux.HandleFunc("/submitted", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "the form was submitted")
	})
	// /attempt moves itself to "localhost", which is not the host the allowlist
	// names (127.0.0.1). The interceptor must refuse the navigation instead of
	// rendering Chrome's error page as if it were content.
	mux.HandleFunc("/attempt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Attempt</title><script>
location.href = "http://localhost:`+serverPort(baseURL)+`/leak";
</script></head><body>attempting</body></html>`)
	})
	mux.HandleFunc("/leak", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "leaked")
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	baseURL = server.URL

	// The DevTools endpoint must answer before there is any point building a
	// session: chromedp dials lazily, so a dead URL would surface as a test
	// failure instead of a skip.
	if err := probeDevtools(rawURL); err != nil {
		t.Skipf("BROWSER_URL=%s does not answer (%v): this test needs a running Chromium (external service)", rawURL, err)
	}

	seed := strings.TrimSpace(os.Getenv("BROWSE_TEST_URL"))
	local := seed == ""
	if local {
		seed = server.URL + "/"
	}

	// The guard allows private addresses only because the fixture lives on
	// loopback; the same guard without that flag is what refuses them in
	// production (see ssrf_test.go).
	guard := security.NewGuard(true, 2*time.Second)
	caps := Caps{
		MaxSteps:     8,
		Budget:       30 * time.Second,
		MaxBytes:     64 << 10,
		AllowedHosts: []string{hostOf(t, seed)},
	}
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()

	sess, err := NewChromedpSession(parent, ChromedpConfig{URL: rawURL, Guard: guard, Caps: caps})
	if err != nil {
		t.Fatalf("NewChromedpSession: %v", err)
	}
	runner, err := NewRunner(sess, caps, guard)
	if err != nil {
		_ = sess.Close()
		t.Fatalf("NewRunner: %v", err)
	}
	defer func() { _ = runner.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	opened, err := runner.Open(ctx, seed)
	if err != nil {
		if local {
			t.Skipf("Chromium cannot reach the local fixture (%v); set BROWSE_TEST_URL to a page it can load", err)
		}
		t.Fatalf("Open(%s): %v", seed, err)
	}
	if opened.Text == "" {
		t.Fatal("observation has no text: the snapshot did not read the rendered DOM")
	}
	if opened.Elapsed <= 0 {
		t.Fatalf("elapsed = %s, want a real measurement", opened.Elapsed)
	}
	if !strings.HasPrefix(opened.URL, "http://") && !strings.HasPrefix(opened.URL, "https://") {
		t.Fatalf("observation url = %q", opened.URL)
	}
	if local {
		if opened.Title != "Browse IT" || !strings.Contains(opened.Text, "Integration") {
			t.Fatalf("observation title=%q text=%q", opened.Title, opened.Text)
		}
		if len(opened.Links) == 0 {
			t.Fatal("links were not collected from the rendered page")
		}
	}

	// A screenshot is the one thing that proves a renderer, not a parser, ran.
	shot, err := runner.Screenshot(ctx)
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if len(shot) < 8 || string(shot[:4]) != "\x89PNG" {
		t.Fatalf("screenshot is not a png: %d bytes", len(shot))
	}

	if !local {
		return // a caller-supplied page has unknown markup: the flow ends here
	}

	// A form submission must not happen. Clicking submit either fails at the
	// interceptor or leaves the session on the same page; landing on /submitted
	// is the failure this test exists for.
	if submitted, err := runner.Click(ctx, "#submit"); err == nil {
		if strings.Contains(submitted.URL, "/submitted") {
			t.Fatalf("form submission went through: %q", submitted.URL)
		}
	} else if !Denied(err) {
		t.Fatalf("clicking submit failed for a non-policy reason: %v", err)
	}

	clicked, err := runner.Click(ctx, "#next")
	if err != nil {
		t.Fatalf("Click(%q): %v", "#next", err)
	}
	if !strings.HasSuffix(clicked.URL, "/second") || clicked.Title != "Second" {
		t.Fatalf("click observation url=%q title=%q", clicked.URL, clicked.Title)
	}

	read, err := runner.Read(ctx, "body")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !strings.Contains(read.Text, "Second page.") {
		t.Fatalf("read text = %q", read.Text)
	}

	// The last assertion is the security one: a page that navigates itself to a
	// host outside the allowlist must be refused by the interceptor, and the
	// refusal must arrive as a typed denial rather than an error page.
	if _, err := runner.Open(ctx, server.URL+"/attempt"); !errors.Is(err, ErrHostBlocked) {
		t.Fatalf("self-navigation to a blocked host: err = %v, want ErrHostBlocked", err)
	}

	if runner.Steps() != 6 {
		t.Fatalf("steps = %d, want 6 (open, screenshot, submit, click, read, attempt)", runner.Steps())
	}
}

// serverPort is the port of a URL built by httptest.
func serverPort(rawURL string) string {
	u, _, err := parseTarget(rawURL)
	if err != nil {
		return ""
	}
	return u.Port()
}

// probeDevtools checks the browser's DevTools HTTP endpoint, the same way the
// extractor's health check does.
func probeDevtools(rawURL string) error {
	endpoint := devtoolsHTTPEndpoint(rawURL)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/json/version", nil)
	if err != nil {
		return err
	}
	// Chrome's DevTools server rejects requests whose Host is not an IP or
	// localhost (it answers 500), so set it explicitly.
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

// hostOf returns the hostname of rawURL, which is the form the allowlist compares:
// entries are hosts, not host:port, because the port is part of the URL a page can
// choose, not of the authority the allowlist grants.
func hostOf(t *testing.T, rawURL string) string {
	t.Helper()
	u, _, err := parseTarget(rawURL)
	if err != nil {
		t.Fatalf("parse %s: %v", rawURL, err)
	}
	return NormalizeHost(u.Hostname())
}
