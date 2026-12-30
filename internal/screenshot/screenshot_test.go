package screenshot

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/security"
)

func TestRequestValidate(t *testing.T) {
	cases := []struct {
		name    string
		req     Request
		wantErr bool
		wantSub string
	}{
		{name: "missing url", req: Request{}, wantErr: true, wantSub: "url is required"},
		{name: "blank url", req: Request{URL: "   "}, wantErr: true, wantSub: "url is required"},
		{name: "bad scheme", req: Request{URL: "ftp://example.com"}, wantErr: true, wantSub: "http(s)"},
		{name: "relative url", req: Request{URL: "/pricing"}, wantErr: true, wantSub: "http(s)"},
		{name: "no host", req: Request{URL: "https://"}, wantErr: true, wantSub: "host"},
		{name: "credentials", req: Request{URL: "https://user:pass@example.com"}, wantErr: true, wantSub: "credentials"},
		{name: "control character", req: Request{URL: "https://example.com/\x00"}, wantErr: true},
		{name: "width below the band", req: Request{URL: "https://example.com", Width: MinWidth - 1}, wantErr: true, wantSub: "width"},
		{name: "width above the band", req: Request{URL: "https://example.com", Width: MaxWidth + 1}, wantErr: true, wantSub: "width"},
		{name: "negative width", req: Request{URL: "https://example.com", Width: -1}, wantErr: true, wantSub: "width"},
		{name: "zero width means default", req: Request{URL: "https://example.com"}},
		{name: "minimum width", req: Request{URL: "http://example.com", Width: MinWidth}},
		{name: "maximum width", req: Request{URL: "http://example.com", Width: MaxWidth}},
		{name: "full page", req: Request{URL: "https://example.com/a?b=c#top", FullPage: true, Width: 1024}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Validate(%+v) = nil, want an error", tc.req)
				}
				if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("Validate(%+v) = %q, want it to mention %q", tc.req, err, tc.wantSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate(%+v) = %v, want nil", tc.req, err)
			}
		})
	}
}

func TestRequestNormalized(t *testing.T) {
	cases := []struct {
		name string
		in   Request
		want Request
	}{
		{name: "default width", in: Request{URL: "https://example.com"}, want: Request{URL: "https://example.com", Width: DefaultWidth}},
		{name: "trims the url", in: Request{URL: "  https://example.com  "}, want: Request{URL: "https://example.com", Width: DefaultWidth}},
		{name: "keeps an explicit width", in: Request{URL: "https://example.com", Width: 800, FullPage: true}, want: Request{URL: "https://example.com", Width: 800, FullPage: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.in.Normalized(); got != tc.want {
				t.Fatalf("Normalized() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestIsPNG(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want bool
	}{
		{name: "tiny png", in: tinyPNG(), want: true},
		{name: "empty", in: nil, want: false},
		{name: "signature only", in: []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, want: true},
		{name: "html", in: []byte("<html></html>"), want: false},
		{name: "jpeg", in: []byte{0xff, 0xd8, 0xff, 0xe0}, want: false},
		{name: "truncated signature", in: []byte{0x89, 'P', 'N'}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPNG(tc.in); got != tc.want {
				t.Fatalf("IsPNG(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestFakeCapturerPNGIsReal guards the fixture itself: a hand-rolled header would
// let a cache test pass while clients reject the body.
func TestFakeCapturerPNGIsReal(t *testing.T) {
	if _, err := png.DecodeConfig(bytes.NewReader(tinyPNG())); err != nil {
		t.Fatalf("tinyPNG does not decode: %v", err)
	}
}

func TestFakeCapturerRecords(t *testing.T) {
	fake := NewFakeCapturer()
	want := Request{URL: "https://example.com", FullPage: true, Width: 800}
	got, err := fake.Capture(context.Background(), want)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if !IsPNG(got) {
		t.Fatalf("Capture returned %d bytes that are not a png", len(got))
	}
	if fake.Calls() != 1 {
		t.Fatalf("Calls = %d, want 1", fake.Calls())
	}
	if fake.LastRequest() != want {
		t.Fatalf("LastRequest = %+v, want %+v", fake.LastRequest(), want)
	}
	// The returned slice is a copy: mutating it must not change the next capture.
	got[1] = 'X'
	again, err := fake.Capture(context.Background(), want)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	if !IsPNG(again) {
		t.Fatal("the fake handed out a shared buffer")
	}
	boom := errors.New("boom")
	fake.SetError(boom)
	if _, err := fake.Capture(context.Background(), want); !errors.Is(err, boom) {
		t.Fatalf("Capture error = %v, want boom", err)
	}
	if fake.Calls() != 3 {
		t.Fatalf("Calls = %d, want 3", fake.Calls())
	}
}

func TestNewChromedpNeedsAnEndpoint(t *testing.T) {
	guard := security.NewGuard(false, time.Second)
	for _, raw := range []string{"", "   ", "off", "OFF"} {
		t.Run(raw, func(t *testing.T) {
			if _, err := NewChromedp(context.Background(), ChromedpConfig{URL: raw, Guard: guard}); !errors.Is(err, ErrNotConfigured) {
				t.Fatalf("NewChromedp(%q) error = %v, want ErrNotConfigured", raw, err)
			}
		})
	}
	if _, err := NewChromedp(context.Background(), ChromedpConfig{URL: "browser:9222", Guard: guard}); err == nil {
		t.Fatal("NewChromedp accepted an endpoint with no scheme")
	}
}

func TestNewChromedpNeedsTheGuard(t *testing.T) {
	if _, err := NewChromedp(context.Background(), ChromedpConfig{URL: "ws://127.0.0.1:9222"}); err == nil {
		t.Fatal("NewChromedp built a capturer with no ssrf guard")
	}
}

// TestCaptureRefusesBeforeDialing covers the decisions that must not need a
// browser: argument validation and the guard. The endpoint below does not exist,
// so a test that passes proves neither check reached the network.
func TestCaptureRefusesBeforeDialing(t *testing.T) {
	guard := security.NewGuard(false, time.Second)
	c, err := NewChromedp(context.Background(), ChromedpConfig{
		URL: "ws://127.0.0.1:1", Guard: guard, Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewChromedp: %v", err)
	}
	defer c.Close()

	if _, err := c.Capture(context.Background(), Request{URL: "ftp://example.com"}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad scheme error = %v, want ErrInvalidRequest", err)
	}
	if _, err := c.Capture(context.Background(), Request{URL: "https://example.com", Width: MaxWidth + 1}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad width error = %v, want ErrInvalidRequest", err)
	}
	blocked := []string{"http://10.0.0.1/", "http://127.0.0.1/", "http://169.254.169.254/latest/meta-data/", "http://[::1]/"}
	for _, raw := range blocked {
		if _, err := c.Capture(context.Background(), Request{URL: raw}); !errors.Is(err, security.ErrBlockedAddress) {
			t.Fatalf("Capture(%s) error = %v, want ErrBlockedAddress", raw, err)
		}
	}
}

// TestNilCapturerIsNotConfigured keeps a wiring mistake (a nil *Chromedp in the
// interface) answering 503 instead of panicking inside a request.
func TestNilCapturerIsNotConfigured(t *testing.T) {
	var c *Chromedp
	if _, err := c.Capture(context.Background(), Request{URL: "https://example.com"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("nil capturer error = %v, want ErrNotConfigured", err)
	}
	c.Close() // must not panic
}

func TestSettleActionRespectsTheDeadline(t *testing.T) {
	// One poll without a browser is enough to prove the action bails out on a
	// cancelled context instead of spinning until idleDeadline.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := settleAction(time.Millisecond).Do(ctx); err == nil {
		t.Fatal("settleAction returned nil on a cancelled context")
	}
}
