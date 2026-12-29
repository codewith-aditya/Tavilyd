package browse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	cdppage "github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"

	"github.com/astralabs/tavilyd/internal/security"
)

// maxObservationLinks bounds Observation.Links so a page with ten thousand
// anchors cannot turn one observation into a megabyte of JSON.
const maxObservationLinks = 200

// formGuardJS blocks the two page-level escapes that a click can reach: a form
// submission and a popup. The network interceptor blocks both again, because a
// script injected into someone else's page is a convenience, not a boundary.
const formGuardJS = `(() => {
  document.addEventListener('submit', function (e) { e.preventDefault(); e.stopPropagation(); }, true);
  try { HTMLFormElement.prototype.submit = function () {}; } catch (e) {}
  try { HTMLFormElement.prototype.requestSubmit = function () {}; } catch (e) {}
  try { window.open = function () { return null; }; } catch (e) {}
})();`

// ChromedpConfig configures the Chromium-backed Session.
type ChromedpConfig struct {
	// URL is the DevTools endpoint, e.g. ws://browser:9222 (BROWSER_URL).
	URL string
	// Guard re-validates every document navigation, including redirects. It
	// should be the same guard the extractor uses, so one SSRF_ALLOWLIST
	// decides both tiers.
	Guard *security.Guard
	// Caps supplies the host allowlist and the in-page text ceiling.
	Caps Caps
	// Log receives per-event debug lines. Optional.
	Log *slog.Logger
}

// ChromedpFactory adapts ChromedpConfig to the SessionFactory a Pool wants.
func ChromedpFactory(cfg ChromedpConfig) SessionFactory {
	return func(ctx context.Context) (Session, error) {
		return NewChromedpSession(ctx, cfg)
	}
}

// NewChromedpSession attaches one tab on the remote Chromium to a Session. The
// parent context is the session's lifetime: cancelling it closes the tab, so pass
// the lifetime of the job that owns the session, not a per-call timeout.
//
// Nothing is dialled here: chromedp connects on the first Open, so a cold browser
// does not block startup and a browser that is down fails the step, not the
// process. The session owns an isolated browser context (no cookies, no storage
// from any other session) and one tab.
func NewChromedpSession(parent context.Context, cfg ChromedpConfig) (Session, error) {
	if parent == nil {
		return nil, errors.New("browse: nil context")
	}
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("browse: BROWSER_URL is empty; the browsing runtime needs a chromium endpoint")
	}
	if cfg.Guard == nil {
		return nil, errors.New("browse: a chromium session needs the ssrf guard")
	}
	caps := cfg.Caps.WithDefaults()
	if err := caps.Validate(); err != nil {
		return nil, err
	}
	// The session's own policy only answers "may this navigation be loaded at
	// all". It keeps no step count: the agent-facing budget lives in Runner, and
	// a network-level check that could also refuse on step count would make a
	// page's own background requests compete with the agent for steps.
	pol, err := NewPolicy(caps, cfg.Guard, WithLogger(cfg.Log))
	if err != nil {
		return nil, err
	}

	allocCtx, allocCancel := chromedp.NewRemoteAllocator(parent, cfg.URL)
	tabCtx, tabCancel := chromedp.NewContext(allocCtx, chromedp.WithErrorf(func(format string, args ...any) {
		if cfg.Log != nil {
			cfg.Log.Debug("chromedp", "msg", fmt.Sprintf(format, args...))
		}
	}))
	s := &chromedpSession{
		pol: pol, caps: caps, log: cfg.Log, url: strings.TrimSpace(cfg.URL),
		tabCtx: tabCtx, tabCancel: tabCancel, allocCancel: allocCancel,
	}
	chromedp.ListenTarget(tabCtx, s.onEvent)
	return s, nil
}

type chromedpSession struct {
	pol  *Policy
	caps Caps
	log  *slog.Logger
	url  string

	tabCtx      context.Context
	tabCancel   context.CancelFunc
	allocCancel context.CancelFunc

	scriptOnce sync.Once

	// exec is the tab's CDP executor, captured from the first Run. The event
	// listener has no context of its own, and a CDP command issued on a context
	// without an executor is silently refused (cdp.ErrInvalidContext), which
	// would leave every paused request paused and every navigation hanging.
	execMu sync.RWMutex
	exec   cdp.Executor

	mu      sync.Mutex
	ready   bool
	closed  bool
	blocked error
}

// Open navigates and captures the page.
func (s *chromedpSession) Open(ctx context.Context, rawURL string) (Observation, error) {
	if err := s.usable(); err != nil {
		return Observation{}, err
	}
	if err := s.ensureTab(); err != nil {
		return Observation{}, err
	}
	// The network interceptor needs the same allowlist the runner used. The
	// runner has already validated this URL, so this cannot fail for a reason
	// the caller has not just been told about.
	if err := s.pol.Seed(rawURL); err != nil {
		return Observation{}, err
	}
	s.takeBlocked() // a denial from an earlier step must not be returned now
	runCtx, cancel := s.runCtx(ctx)
	defer cancel()

	var obs Observation
	err := chromedp.Run(runCtx,
		s.setup(),
		chromedp.Navigate(rawURL),
		waitForIdle(150*time.Millisecond),
		s.snapshot(&obs),
	)
	if blocked := s.takeBlocked(); blocked != nil {
		// A page that redirected itself, submitted a form or hit a blocked
		// host during the step leaves Chrome on an error page. Returning the
		// denial instead of that page keeps a refusal from arriving as content.
		return Observation{}, blocked
	}
	if err != nil {
		return Observation{}, fmt.Errorf("browse: open %s: %w", rawURL, err)
	}
	return obs, nil
}

// Click clicks the first element matching selector and captures the resulting
// page, which may be the same page.
func (s *chromedpSession) Click(ctx context.Context, selector string) (Observation, error) {
	if err := s.usable(); err != nil {
		return Observation{}, err
	}
	if err := s.ensureTab(); err != nil {
		return Observation{}, err
	}
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return Observation{}, errNoSelector
	}
	s.takeBlocked()
	runCtx, cancel := s.runCtx(ctx)
	defer cancel()

	var obs Observation
	err := chromedp.Run(runCtx,
		chromedp.Click(selector, chromedp.ByQuery),
		waitForIdle(150*time.Millisecond),
		s.snapshot(&obs),
	)
	if blocked := s.takeBlocked(); blocked != nil {
		return Observation{}, blocked
	}
	if err != nil {
		return Observation{}, fmt.Errorf("browse: click %q: %w", selector, err)
	}
	return obs, nil
}

// Read returns the text of selector, or the whole page when selector is empty.
func (s *chromedpSession) Read(ctx context.Context, selector string) (Observation, error) {
	if err := s.usable(); err != nil {
		return Observation{}, err
	}
	if err := s.ensureTab(); err != nil {
		return Observation{}, err
	}
	selector = strings.TrimSpace(selector)
	runCtx, cancel := s.runCtx(ctx)
	defer cancel()

	if selector == "" || selector == "body" || selector == "html" {
		var obs Observation
		if err := chromedp.Run(runCtx, s.snapshot(&obs)); err != nil {
			return Observation{}, fmt.Errorf("browse: read page: %w", err)
		}
		return obs, nil
	}
	expr, err := elementTextJS(selector, s.caps.MaxBytes)
	if err != nil {
		return Observation{}, err
	}
	var element elementText
	var obs Observation
	if err := chromedp.Run(runCtx,
		chromedp.Evaluate(expr, &element),
		chromedp.Location(&obs.URL),
		chromedp.Title(&obs.Title),
	); err != nil {
		return Observation{}, fmt.Errorf("browse: read %q: %w", selector, err)
	}
	if !element.Found {
		return Observation{}, fmt.Errorf("browse: read %q: no element matches", selector)
	}
	obs.Text = element.Text
	return obs, nil
}

// Screenshot captures the visible page as PNG.
func (s *chromedpSession) Screenshot(ctx context.Context) ([]byte, error) {
	if err := s.usable(); err != nil {
		return nil, err
	}
	if err := s.ensureTab(); err != nil {
		return nil, err
	}
	runCtx, cancel := s.runCtx(ctx)
	defer cancel()
	var shot []byte
	if err := chromedp.Run(runCtx, chromedp.CaptureScreenshot(&shot)); err != nil {
		return nil, fmt.Errorf("browse: screenshot: %w", err)
	}
	return shot, nil
}

// Close detaches and closes the tab, then the allocator connection.
func (s *chromedpSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	var err error
	if s.tabCtx != nil {
		err = chromedp.Cancel(s.tabCtx)
	}
	if s.tabCancel != nil {
		s.tabCancel()
	}
	if s.allocCancel != nil {
		s.allocCancel()
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("browse: close tab: %w", err)
	}
	return nil
}

// ensureTab attaches the tab before the first step.
//
// chromedp binds the target's event loop to the context of the Run that creates
// it, so the first Run must not be one whose context is cancelled when the step
// ends: the target would keep a dead context and every later command would
// return "context canceled". The connection is dialled here, on the session's own
// context, which chromedp bounds with its own dial timeout.
func (s *chromedpSession) ensureTab() error {
	s.mu.Lock()
	ready := s.ready
	s.mu.Unlock()
	if ready {
		return nil
	}
	if err := chromedp.Run(s.tabCtx, chromedp.ActionFunc(func(context.Context) error { return nil })); err != nil {
		return fmt.Errorf("browse: connect to %s: %w", s.url, err)
	}
	s.mu.Lock()
	s.ready = true
	s.mu.Unlock()
	return nil
}

// setup prepares the tab for one navigation. It runs before every Navigate
// because interception is cheap to re-arm and expensive to lose: a renderer that
// restarted after a crash would otherwise browse unguarded.
func (s *chromedpSession) setup() chromedp.Action {
	return chromedp.ActionFunc(func(ctx context.Context) error {
		// Keep the tab's executor: the listener below answers CDP commands
		// from another goroutine and needs one (see exec).
		if c := chromedp.FromContext(ctx); c != nil && c.Target != nil {
			s.execMu.Lock()
			s.exec = c.Target
			s.execMu.Unlock()
		}
		// Downloads are denied at the browser level: the Page domain no longer
		// exposes setDownloadBehavior, so the command goes to the browser
		// target. A browser too old, or a proxy that drops it, is logged rather
		// than fatal; the request interceptors below still apply.
		if c := chromedp.FromContext(ctx); c != nil && c.Browser != nil {
			err := cdpbrowser.SetDownloadBehavior(cdpbrowser.SetDownloadBehaviorBehaviorDeny).Do(cdp.WithExecutor(ctx, c.Browser))
			if err != nil {
				s.debug("deny downloads", err)
			}
		}
		if err := fetch.Enable().WithPatterns([]*fetch.RequestPattern{
			{URLPattern: "*", RequestStage: fetch.RequestStageRequest},
		}).Do(ctx); err != nil {
			return fmt.Errorf("browse: enable request interception: %w", err)
		}
		s.scriptOnce.Do(func() {
			if _, err := cdppage.AddScriptToEvaluateOnNewDocument(formGuardJS).Do(ctx); err != nil {
				s.debug("form guard script", err)
			}
		})
		return nil
	})
}

// snapshot captures URL, title, text and links in one round trip.
func (s *chromedpSession) snapshot(obs *Observation) chromedp.Action {
	return chromedp.ActionFunc(func(ctx context.Context) error {
		var got pageSnapshot
		if err := chromedp.Evaluate(s.snapshotJS(), &got).Do(ctx); err != nil {
			return err
		}
		obs.URL, obs.Title, obs.Text = got.URL, got.Title, got.Text
		obs.Links = got.Links
		if obs.Links == nil {
			obs.Links = []string{}
		}
		return nil
	})
}

// snapshotJS returns everything an observation needs in one evaluation. The text
// is already cut to the cap here so a pathological page does not have to cross
// the websocket to be truncated on the other side.
func (s *chromedpSession) snapshotJS() string {
	return fmt.Sprintf(`(() => {
  const root = document.body || document.documentElement;
  const text = (root && root.innerText) || "";
  const anchors = Array.from(document.querySelectorAll("a[href]")).slice(0, %d);
  return {
    url: location.href,
    title: document.title || "",
    text: text.slice(0, %d),
    links: anchors.map(a => a.href)
  };
})()`, maxObservationLinks, s.caps.MaxBytes)
}

// onEvent is the network sentinel: it decides which subresources load and which
// navigations are allowed to leave the tab.
func (s *chromedpSession) onEvent(ev any) {
	switch e := ev.(type) {
	case *fetch.EventRequestPaused:
		s.onRequestPaused(e)
	case *cdpbrowser.EventDownloadWillBegin:
		s.block(fmt.Errorf("%w: download %q", ErrBlockedAction, e.SuggestedFilename))
	}
}

func (s *chromedpSession) onRequestPaused(paused *fetch.EventRequestPaused) {
	if paused == nil || paused.Request == nil {
		return
	}
	switch paused.ResourceType {
	case network.ResourceTypeDocument:
		go s.onDocument(paused)
	case network.ResourceTypeImage, network.ResourceTypeFont,
		network.ResourceTypeMedia, network.ResourceTypeManifest:
		// Images, fonts and media are not needed to read a page, and a
		// third-party tracker or a pixel beacon is exactly this shape.
		go s.failRequest(paused.RequestID)
	default:
		go s.continueRequest(paused.RequestID)
	}
}

// onDocument validates one document request: the method (a form POST never
// leaves), the scheme, the host allowlist and the address. A redirect lands here
// too, because each hop is a new document request.
func (s *chromedpSession) onDocument(paused *fetch.EventRequestPaused) {
	if method := strings.ToUpper(paused.Request.Method); method != "GET" && method != "HEAD" {
		s.block(fmt.Errorf("%w: %s navigation to %s", ErrBlockedAction, method, paused.Request.URL))
		s.failRequest(paused.RequestID)
		return
	}
	vctx, cancel := s.commandCtx(2 * time.Second)
	defer cancel()
	if _, err := s.pol.ValidateNavigation(vctx, paused.Request.URL); err != nil {
		s.block(err)
		s.failRequest(paused.RequestID)
		return
	}
	s.continueRequest(paused.RequestID)
}

func (s *chromedpSession) block(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	if s.blocked == nil {
		s.blocked = err
	}
	s.mu.Unlock()
	if s.log != nil {
		s.log.Debug("browse blocked", "error", err, "reason", DenialKind(err))
	}
}

func (s *chromedpSession) takeBlocked() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.blocked
	s.blocked = nil
	return err
}

func (s *chromedpSession) usable() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("browse: use after close: %w", ErrClosed)
	}
	return nil
}

func (s *chromedpSession) debug(msg string, err error) {
	if s.log != nil {
		s.log.Debug("browse: "+msg, "error", err)
	}
}

// runCtx derives a context that carries chromedp's tab and still dies when the
// caller's context does. chromedp.Run needs its own context value, and the
// caller's deadline must not be lost, so the two are combined here rather than by
// asking callers to know about chromedp.
func (s *chromedpSession) runCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(s.tabCtx)
	stop := context.AfterFunc(ctx, cancel)
	return runCtx, func() {
		stop()
		cancel()
	}
}

func (s *chromedpSession) failRequest(id fetch.RequestID) {
	ctx, cancel := s.commandCtx(time.Second)
	defer cancel()
	if err := fetch.FailRequest(id, network.ErrorReasonBlockedByClient).Do(ctx); err != nil {
		s.debug("fail request", err)
	}
}

func (s *chromedpSession) continueRequest(id fetch.RequestID) {
	ctx, cancel := s.commandCtx(time.Second)
	defer cancel()
	if err := fetch.ContinueRequest(id).Do(ctx); err != nil {
		s.debug("continue request", err)
	}
}

// commandCtx builds a context for a CDP command issued outside a Run, carrying
// the tab's executor and a short deadline.
func (s *chromedpSession) commandCtx(timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(s.tabCtx, timeout)
	s.execMu.RLock()
	exec := s.exec
	s.execMu.RUnlock()
	if exec != nil {
		ctx = cdp.WithExecutor(ctx, exec)
	}
	return ctx, cancel
}

type pageSnapshot struct {
	URL   string   `json:"url"`
	Title string   `json:"title"`
	Text  string   `json:"text"`
	Links []string `json:"links"`
}

type elementText struct {
	Found bool   `json:"found"`
	Text  string `json:"text"`
}

// elementTextJS returns the text of the first element matching selector, or
// found=false. The selector is JSON-encoded so a quote in it cannot break out of
// the expression and become script.
func elementTextJS(selector string, max int) (string, error) {
	encoded, err := json.Marshal(selector)
	if err != nil {
		return "", fmt.Errorf("browse: selector %q: %w", selector, err)
	}
	return fmt.Sprintf(`(() => {
  const el = document.querySelector(%s);
  if (!el) { return { found: false, text: "" }; }
  const text = el.innerText || el.textContent || "";
  return { found: true, text: text.slice(0, %d) };
})()`, encoded, max), nil
}

// idleProbe is one sample of "has this page stopped changing". timeOrigin changes
// when a new document commits, which is how a click that navigates is told apart
// from a click that merely redraws.
const idleProbeJS = `(() => ({
  ready: document.readyState,
  origin: performance.timeOrigin || 0,
  resources: performance.getEntriesByType("resource").length
}))()`

type docState struct {
	Ready     string  `json:"ready"`
	Origin    float64 `json:"origin"`
	Resources int     `json:"resources"`
}

// waitForIdle waits until the document is complete and two consecutive probes saw
// the same document with the same number of resource requests, then lets it
// settle briefly. It is bounded: a page that never stops loading is snapshotted
// with whatever rendered, because the step's budget is the caller's, not the
// page's.
func waitForIdle(settle time.Duration) chromedp.Action {
	return chromedp.ActionFunc(func(ctx context.Context) error {
		deadline := time.Now().Add(3 * time.Second)
		var last docState
		stable := 0
		first := true
		for {
			var st docState
			if err := chromedp.Evaluate(idleProbeJS, &st).Do(ctx); err != nil {
				return err
			}
			if !first && st == last && st.Ready == "complete" {
				stable++
				if stable >= 2 {
					if settle > 0 {
						select {
						case <-time.After(settle):
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return nil
				}
			} else {
				stable = 0
			}
			first = false
			last = st
			if time.Now().After(deadline) {
				return nil
			}
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
}

// devtoolsHTTPEndpoint converts ws://host:port/path to http://host:port, the same
// form the extractor's health probe uses.
func devtoolsHTTPEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	scheme := "http"
	if u.Scheme == "wss" {
		scheme = "https"
	}
	return scheme + "://" + u.Host
}
