// Package screenshot renders one URL to a PNG.
//
// It is a single-shot renderer, not a second extraction tier and not a browser a
// caller drives: one tab, one navigation, one picture, then the tab is closed.
// Every navigation hop is re-validated by the same SSRF guard the extractor dials
// with, because the browser resolves DNS itself and a redirect is the obvious way
// to steer it at an internal address.
package screenshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

const (
	// MinWidth and MaxWidth bound the viewport. Below 320 the page collapses into
	// a mobile layout most callers did not ask for; above 1920 the PNG costs more
	// bytes than the extra pixels are worth.
	MinWidth = 320
	MaxWidth = 1920
	// DefaultWidth is the viewport width when the request leaves it out.
	DefaultWidth = 1280
)

// Request is one capture: which URL, whether the whole page, and how wide.
//
// The JSON tags are the public request body: POST /screenshot decodes this struct
// directly, so a field added here is a field the API accepts.
type Request struct {
	URL      string `json:"url"`
	FullPage bool   `json:"full_page"`
	Width    int    `json:"width"`
}

// Capturer renders a URL to PNG bytes. The only implementation that talks to a
// browser is *Chromedp; FakeCapturer is what the offline tests use.
type Capturer interface {
	Capture(ctx context.Context, req Request) ([]byte, error)
}

var (
	// ErrNotConfigured reports that no browser endpoint was configured, which is a
	// supported deployment (the endpoint answers 503 rather than pretending).
	ErrNotConfigured = errors.New("screenshot: no browser endpoint is configured")
	// ErrInvalidRequest reports a request the capturer refuses before touching the
	// browser. The API validates first, so this is a guard, not a normal path.
	ErrInvalidRequest = errors.New("screenshot: invalid request")
	// ErrTooLarge reports a capture that exceeded the byte cap. The PNG is
	// dropped instead of being served truncated: half an image is not an image.
	ErrTooLarge = errors.New("screenshot: capture exceeds the size cap")
)

// pngMagic is the 8-byte PNG signature.
var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// IsPNG reports whether b starts with the PNG signature.
func IsPNG(b []byte) bool {
	return len(b) >= len(pngMagic) && bytes.Equal(b[:len(pngMagic)], pngMagic)
}

// Normalized trims the URL and fills in the default width. It is applied before
// validation and before the cache key is derived, so "no width" and "width 1280"
// are one entry and one picture.
func (r Request) Normalized() Request {
	out := r
	out.URL = strings.TrimSpace(r.URL)
	if out.Width == 0 {
		out.Width = DefaultWidth
	}
	return out
}

// Validate checks the URL shape and the width band.
//
// It deliberately does not resolve the host: resolution belongs to the capturer's
// SSRF guard, which must resolve again at capture time to defeat DNS rebinding.
func (r Request) Validate() error {
	raw := strings.TrimSpace(r.URL)
	if raw == "" {
		return errors.New("url is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("url is not a valid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("url must be an absolute http(s) URL")
	}
	if u.Host == "" {
		return errors.New("url must include a host")
	}
	if u.User != nil {
		return errors.New("url must not contain credentials")
	}
	// A zero width means "default", so it is accepted here and filled in by
	// Normalized.
	if r.Width != 0 && (r.Width < MinWidth || r.Width > MaxWidth) {
		return fmt.Errorf("width must be between %d and %d", MinWidth, MaxWidth)
	}
	return nil
}
