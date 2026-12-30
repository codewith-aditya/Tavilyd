package screenshot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"

	"github.com/astralabs/tavilyd/internal/security"
)

const (
	// viewportHeight is the visible frame height for a viewport capture. It is
	// fixed because the public request only carries a width: a caller that wants
	// more page asks for full_page, which is the honest way to say it.
	viewportHeight = 900
	// idleDeadline bounds the wait for the page to settle. A page with a
	// heartbeating request never reaches "quiet", and a screenshot of a page that
	// is still painting is better than no screenshot at all.
	idleDeadline = 3 * time.Second
	// navigationValidationTimeout bounds the guard's DNS lookup per navigation, so
	// a slow resolver cannot eat the render budget.
	navigationValidationTimeout = 800 * time.Millisecond
	// DefaultSettle is how long a complete document is left alone before the
	// capture, so late fonts and hero images land in the frame.
	DefaultSettle = 250 * time.Millisecond
)

// ChromedpConfig configures the Chromium-backed Capturer.
type ChromedpConfig struct {
	// URL is the DevTools endpoint from BROWSER_URL: ws://, wss://, http:// or
	// https://. Empty (or "off") means "there is no browser here", which is a
	// supported configuration rather than an error.
	URL string
	// Timeout is the hard ceiling for one capture, navigation included
	// (SCREENSHOT_TIMEOUT).
	Timeout time.Duration
	// MaxBytes drops a capture that came back larger than SCREENSHOT_MAX_BYTES.
	MaxBytes int64
	// Guard re-validates the URL and every document navigation, including
	// redirects. It should be the same guard the extractor uses, so one
	// ALLOW_PRIVATE_IPS/SSRF_ALLOWLIST decides both.
	Guard *security.Guard
	// Settle overrides DefaultSettle when set.
	Settle time.Duration
	// Log receives per-event debug lines. Optional.
	Log *slog.Logger
}

// Chromedp renders URLs by driving one tab on the remote Chromium named by
// BROWSER_URL.
//
// The allocator connection is created once and shared: dialing the browser per
// request would pay a websocket handshake and a browser-level session for a
// picture. Tabs are per capture and closed when it finishes.
type Chromedp struct {
	allocCtx context.Context
	cancel   context.CancelFunc
	timeout  time.Duration
	maxBytes int64
	settle   time.Duration
	guard    *security.Guard
	log      *slog.Logger
}

// NewChromedp attaches a capturer to the remote browser. Nothing is dialled here:
// chromedp connects on the first capture, so a browser that is down fails a
// request instead of startup.
func NewChromedp(parent context.Context, cfg ChromedpConfig) (*Chromedp, error) {
	if parent == nil {
		return nil, errors.New("screenshot: nil context")
	}
	endpoint := strings.TrimSpace(cfg.URL)
	if endpoint == "" || strings.EqualFold(endpoint, "off") {
		return nil, ErrNotConfigured
	}
	if u, err := url.Parse(endpoint); err != nil || u.Host == "" {
		return nil, fmt.Errorf("screenshot: BROWSER_URL %q is not a devtools endpoint", cfg.URL)
	}
	if cfg.Guard == nil {
		// A capture without the guard is an open redirect-proxy with a renderer
		// attached, so this is a wiring error and not a degraded mode.
		return nil, errors.New("screenshot: a capture needs the ssrf guard")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	maxBytes := cfg.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 8 << 20
	}
	settle := cfg.Settle
	if settle <= 0 {
		settle = DefaultSettle
	}
	allocCtx, cancel := chromedp.NewRemoteAllocator(parent, endpoint)
	return &Chromedp{
		allocCtx: allocCtx, cancel: cancel,
		timeout: timeout, maxBytes: maxBytes, settle: settle,
		guard: cfg.Guard, log: cfg.Log,
	}, nil
}

// Capture renders req and returns a PNG.
func (c *Chromedp) Capture(ctx context.Context, req Request) ([]byte, error) {
	if c == nil || c.allocCtx == nil {
		return nil, ErrNotConfigured
	}
	req = req.Normalized()
	if err := req.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	// One deadline for resolution, navigation and capture: a slow DNS answer must
	// not buy the renderer extra seconds.
	deadline := time.Now().Add(c.timeout)
	vctx, vcancel := context.WithDeadline(ctx, deadline)
	target, err := c.guard.ValidateURL(vctx, req.URL)
	vcancel()
	if err != nil {
		return nil, fmt.Errorf("screenshot: %w", err)
	}
	png, err := c.render(ctx, target, req, deadline)
	if err != nil {
		return nil, err
	}
	if int64(len(png)) > c.maxBytes {
		return nil, fmt.Errorf("%w: %d bytes, cap is %d", ErrTooLarge, len(png), c.maxBytes)
	}
	return png, nil
}

// render drives the tab and returns the encoded frame.
func (c *Chromedp) render(ctx context.Context, target *security.Target, req Request, deadline time.Time) ([]byte, error) {
	tabCtx, tabCancel := chromedp.NewContext(c.allocCtx, chromedp.WithErrorf(func(format string, args ...any) {
		if c.log != nil {
			c.log.Debug("chromedp", "msg", fmt.Sprintf(format, args...))
		}
	}))
	defer tabCancel()
	// Cancel closes the tab itself; tabCancel alone would only release the context
	// and leave the target open on the shared browser until it idles out.
	defer func() { _ = chromedp.Cancel(tabCtx) }()

	// The run context must descend from the tab context: chromedp looks for its
	// allocator and target there, and a plain request context has neither (Run
	// fails with cdp.ErrInvalidContext). AfterFunc carries the caller hanging up
	// into that chain, which the tab context cannot do on its own.
	runCtx, runCancel := context.WithDeadline(tabCtx, deadline)
	defer runCancel()
	stopCaller := context.AfterFunc(ctx, runCancel)
	defer stopCaller()

	state := newCaptureState(tabCtx)
	chromedp.ListenTarget(tabCtx, c.interceptor(tabCtx, state))

	var png []byte
	capture := chromedp.CaptureScreenshot(&png)
	if req.FullPage {
		// FullScreenshot captures beyond the viewport, which is the whole document;
		// quality 100 is what selects PNG in chromedp.
		capture = chromedp.FullScreenshot(&png, 100)
	}

	err := chromedp.Run(runCtx,
		// Listener commands need an executor and the listener context carries none
		// (fetch.ContinueRequest on it fails with cdp.ErrInvalidContext), so the
		// tab's executor is captured here and handed to the interceptor.
		chromedp.ActionFunc(func(ctx context.Context) error {
			if t := chromedp.FromContext(ctx).Target; t != nil {
				state.setExec(cdp.WithExecutor(ctx, t))
			}
			return nil
		}),
		// Only documents are paused: images, fonts and media must load, because a
		// screenshot with its images blocked is a picture of an empty page.
		fetch.Enable().WithPatterns([]*fetch.RequestPattern{{
			URLPattern:   "*",
			ResourceType: network.ResourceTypeDocument,
			RequestStage: fetch.RequestStageRequest,
		}}),
		chromedp.EmulateViewport(int64(req.Width), viewportHeight),
		chromedp.Navigate(target.URL.String()),
		settleAction(c.settle),
		capture,
	)
	if err != nil {
		// A navigation the guard refused fails as net::ERR_BLOCKED_BY_CLIENT, which
		// says nothing to a caller; the recorded reason does.
		if blocked := state.blocked(); blocked != nil {
			return nil, blocked
		}
		return nil, fmt.Errorf("screenshot: render: %w", err)
	}
	if !IsPNG(png) {
		return nil, fmt.Errorf("screenshot: render: browser returned %d bytes that are not a png", len(png))
	}
	return png, nil
}

// interceptor validates every document navigation the renderer attempts, which
// includes redirects and iframes: the browser resolves DNS on its own, so the
// guard is the only thing that can refuse the hop.
func (c *Chromedp) interceptor(ctx context.Context, state *captureState) func(any) {
	return func(ev any) {
		paused, ok := ev.(*fetch.EventRequestPaused)
		if !ok || paused == nil || paused.Request == nil {
			return
		}
		go func(id fetch.RequestID, raw string) {
			vctx, cancel := context.WithTimeout(ctx, navigationValidationTimeout)
			defer cancel()
			if _, err := c.guard.ValidateURL(vctx, raw); err != nil {
				state.block(fmt.Errorf("screenshot: %w", err))
				if c.log != nil {
					c.log.Warn("blocked screenshot navigation", "url", raw, "error", err)
				}
				failRequest(state.exec(), id)
				return
			}
			_ = fetch.ContinueRequest(id).Do(state.exec())
		}(paused.RequestID, paused.Request.URL)
	}
}

func failRequest(ctx context.Context, id fetch.RequestID) {
	rctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_ = fetch.FailRequest(id, network.ErrorReasonBlockedByClient).Do(rctx)
}

// settleAction waits until the document is complete and its resource count has
// stopped growing, then waits settle so the last paint lands before the capture.
func settleAction(settle time.Duration) chromedp.Action {
	return chromedp.ActionFunc(func(ctx context.Context) error {
		deadline := time.Now().Add(idleDeadline)
		last := -1
		stable := 0
		for {
			var state string
			if err := chromedp.Evaluate(`document.readyState`, &state).Do(ctx); err != nil {
				return err
			}
			var entries int
			if err := chromedp.Evaluate(`performance.getEntriesByType("resource").length`, &entries).Do(ctx); err != nil {
				return err
			}
			if state == "complete" && entries == last {
				stable++
				if stable >= 2 {
					select {
					case <-time.After(settle):
					case <-ctx.Done():
						return ctx.Err()
					}
					return nil
				}
			} else {
				stable = 0
			}
			last = entries
			if time.Now().After(deadline) {
				return nil // bounded: capture what has rendered so far
			}
			select {
			case <-time.After(120 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
}

// captureState carries what the event listener learns into the capture that is
// waiting on it: the tab's executor, and the first navigation the guard refused.
type captureState struct {
	fallback   context.Context
	mu         sync.Mutex
	execCtx    context.Context
	blockedErr error
}

func newCaptureState(fallback context.Context) *captureState {
	return &captureState{fallback: fallback}
}

func (s *captureState) setExec(ctx context.Context) {
	s.mu.Lock()
	s.execCtx = ctx
	s.mu.Unlock()
}

// exec returns the tab executor once Run captured it. Before that it falls back to
// the tab context, which has the allocator but no target.
func (s *captureState) exec() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.execCtx != nil {
		return s.execCtx
	}
	return s.fallback
}

func (s *captureState) block(err error) {
	s.mu.Lock()
	// The first refusal is the one that explains the failure; later iframes are
	// consequences of it.
	if s.blockedErr == nil && errors.Is(err, security.ErrBlockedAddress) {
		s.blockedErr = err
	}
	s.mu.Unlock()
}

func (s *captureState) blocked() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blockedErr
}

// Close releases the allocator connection.
func (c *Chromedp) Close() {
	if c != nil && c.cancel != nil {
		c.cancel()
	}
}
