package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/astralabs/tavilyd/internal/cache"
	"github.com/astralabs/tavilyd/internal/screenshot"
	"github.com/astralabs/tavilyd/internal/security"
)

// errScreenshotUnavailable is the 503 for both "the feature is off" and "there is
// no browser to render with": from a caller's side those are the same fact, and
// naming the difference would describe a deployment's internals for no benefit.
var errScreenshotUnavailable = &APIError{
	Status:  http.StatusServiceUnavailable,
	Message: "Screenshot capture is not configured on this server",
}

// screenshotBody is the POST /screenshot body. Request supplies url, full_page and
// width; api_key is accepted for parity with every other JSON endpoint here.
type screenshotBody struct {
	screenshot.Request
	APIKey string `json:"api_key"`
}

// HandleScreenshot implements POST /screenshot: render one URL and return a PNG.
//
// The response is an image, not JSON, so a cache hit and a fresh render are
// distinguished by a header (X-Screenshot-Cached) instead of a body field. Errors
// keep the JSON envelope, which is what a client's error path already parses.
func (s *Server) HandleScreenshot(w http.ResponseWriter, r *http.Request) {
	var body screenshotBody
	if err := decodeJSON(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.authenticate(r, body.APIKey); err != nil {
		s.fail(w, r, err)
		return
	}
	if s.capturer == nil || !s.cfg.ScreenshotEnabled {
		s.fail(w, r, errScreenshotUnavailable)
		return
	}
	req := body.Request.Normalized()
	if err := req.Validate(); err != nil {
		s.fail(w, r, Errorf(http.StatusBadRequest, "%s", err.Error()))
		return
	}
	// A private address literal is refused before the browser is touched. Hostnames
	// are left to the capturer, which is the only place that can resolve them and
	// must resolve again at capture time to defeat DNS rebinding.
	if err := s.screenshotHostAllowed(r.Context(), req.URL); err != nil {
		s.fail(w, r, err)
		return
	}

	key := cache.ScreenshotKey(req.URL, req.FullPage, req.Width)
	png, cached, err := s.cache.DoWith(r.Context(), key, s.cfg.ScreenshotTTL,
		func(ctx context.Context) ([]byte, bool, error) {
			out, cerr := s.capturer.Capture(ctx, req)
			// A failed render must never be cached: the next caller has to get a
			// real attempt, not the previous request's bad luck.
			return out, cerr == nil, cerr
		})
	if err != nil {
		s.fail(w, r, s.screenshotFailure(err))
		return
	}

	h := w.Header()
	h.Set("Content-Type", "image/png")
	// Set explicitly: the body is already in memory, and a caller that asked for a
	// picture benefits from knowing how many bytes are coming.
	h.Set("Content-Length", strconv.Itoa(len(png)))
	h.Set("X-Screenshot-URL", req.URL)
	// Anything else is a download prompt or a content sniff, and neither is right
	// for bytes we produced ourselves.
	h.Set("X-Content-Type-Options", "nosniff")
	if cached {
		h.Set("X-Screenshot-Cached", "true")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(png)
}

// screenshotHostAllowed refuses an address literal the guard would refuse anyway,
// so the caller gets a 400 instead of a 502 after a wasted render. The guard is
// consulted when wired: it knows ALLOW_PRIVATE_IPS and SSRF_ALLOWLIST, which a
// second copy of the rules here would drift from.
func (s *Server) screenshotHostAllowed(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return Errorf(http.StatusBadRequest, "invalid url: %v", err)
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil {
		return nil
	}
	if s.guard != nil {
		if _, gerr := s.guard.ValidateURL(ctx, raw); gerr != nil {
			return Errorf(http.StatusBadRequest, "URL blocked by security policy")
		}
		return nil
	}
	if bad, _ := security.BlockedIP(ip); bad && !s.cfg.AllowPrivateIPs {
		return Errorf(http.StatusBadRequest, "URL blocked by security policy")
	}
	return nil
}

// screenshotFailure maps a capturer error onto the envelope. The caller's own
// mistakes are 400 (a redirect onto a blocked address is still their URL), a
// missing browser is 503, and everything else is the browser's fault: 502.
func (s *Server) screenshotFailure(err error) error {
	switch {
	case errors.Is(err, screenshot.ErrInvalidRequest):
		return Errorf(http.StatusBadRequest, "%s", truncateReason(err.Error()))
	case errors.Is(err, security.ErrBlockedAddress):
		return Errorf(http.StatusBadRequest, "URL blocked by security policy")
	case errors.Is(err, screenshot.ErrNotConfigured):
		return errScreenshotUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		return Errorf(http.StatusBadGateway, "Screenshot failed: the render timed out after %s", s.cfg.ScreenshotTimeout)
	default:
		return Errorf(http.StatusBadGateway, "Screenshot failed: %s", truncateReason(err.Error()))
	}
}
