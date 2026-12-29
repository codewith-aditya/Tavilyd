package browse

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// Call records one Session call made through a FakeSession, so a test can assert
// the sequence an agent produced ("open", "click", "read") and not just the last
// observation.
type Call struct {
	Kind StepKind
	Arg  string
}

// FakePage is one in-memory page of a FakeSession.
type FakePage struct {
	Title string
	Text  string
	// Links are the absolute hrefs reported in Observation.Links.
	Links []string
	// Click maps a selector to the URL that clicking it navigates to.
	Click map[string]string
	// Read maps a selector to the text that selector returns.
	Read map[string]string
	// Redirect makes this page land somewhere else, the way a 301 does: the
	// observation carries Redirect as its URL and that page's content. It exists
	// so the runner's post-navigation validation can be tested without a browser.
	Redirect string
}

// FakeSession is an in-memory Session for tests. It has no network, no
// JavaScript and no layout: it returns exactly the page table it was given, which
// is what makes a runner test deterministic and offline.
type FakeSession struct {
	mu      sync.Mutex
	pages   map[string]FakePage
	current string
	shot    []byte
	fail    error
	closed  bool
	calls   []Call
}

// NewFakeSession builds a FakeSession over a URL → page table.
func NewFakeSession(pages map[string]FakePage) *FakeSession {
	return &FakeSession{pages: pages, shot: []byte("\x89PNG\r\n\x1a\nfake")}
}

// Open implements Session.
func (f *FakeSession) Open(_ context.Context, rawURL string) (Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, Call{Kind: StepOpen, Arg: rawURL})
	if err := f.takeErr(); err != nil {
		return Observation{}, err
	}
	obs, err := f.land(rawURL)
	if err != nil {
		return Observation{}, err
	}
	f.current = obs.URL
	return obs, nil
}

// Click implements Session.
func (f *FakeSession) Click(_ context.Context, selector string) (Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, Call{Kind: StepClick, Arg: selector})
	if err := f.takeErr(); err != nil {
		return Observation{}, err
	}
	page, ok := f.pages[f.current]
	if !ok {
		return Observation{}, fmt.Errorf("fake: no page loaded")
	}
	target, ok := page.Click[selector]
	if !ok {
		return Observation{}, fmt.Errorf("fake: no clickable %q on %s", selector, f.current)
	}
	obs, err := f.land(target)
	if err != nil {
		return Observation{}, err
	}
	f.current = obs.URL
	return obs, nil
}

// Read implements Session.
func (f *FakeSession) Read(_ context.Context, selector string) (Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, Call{Kind: StepRead, Arg: selector})
	if err := f.takeErr(); err != nil {
		return Observation{}, err
	}
	page, ok := f.pages[f.current]
	if !ok {
		return Observation{}, fmt.Errorf("fake: no page loaded")
	}
	sel := strings.TrimSpace(selector)
	if sel == "" || sel == "body" || sel == "html" {
		return observationOf(f.current, page), nil
	}
	text, ok := page.Read[sel]
	if !ok {
		return Observation{}, fmt.Errorf("fake: no element %q on %s", selector, f.current)
	}
	obs := observationOf(f.current, page)
	obs.Text = text
	// The real session returns links only for a whole-page read; a selector read
	// carries text and location, so the fake must not hand tests links the browser
	// would not.
	obs.Links = nil
	return obs, nil
}

// Screenshot implements Session.
func (f *FakeSession) Screenshot(_ context.Context) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.takeErr(); err != nil {
		return nil, err
	}
	return append([]byte(nil), f.shot...), nil
}

// Close implements Session.
func (f *FakeSession) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

// Calls returns the calls made so far, in order.
func (f *FakeSession) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

// CurrentURL is the page the fake browser is showing.
func (f *FakeSession) CurrentURL() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current
}

// Closed reports whether Close was called.
func (f *FakeSession) Closed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// Fail makes the next Session call return err. It is one-shot so a test can say
// "this click fails" without disabling the rest of the session.
func (f *FakeSession) Fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = err
}

// SetScreenshot replaces the bytes Screenshot returns.
func (f *FakeSession) SetScreenshot(shot []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shot = append([]byte(nil), shot...)
}

func (f *FakeSession) takeErr() error {
	err := f.fail
	f.fail = nil
	return err
}

// land resolves a URL through the page table, following one Redirect hop the way
// a browser follows one 301.
func (f *FakeSession) land(rawURL string) (Observation, error) {
	page, ok := f.pages[rawURL]
	if !ok {
		return Observation{}, fmt.Errorf("fake: no page at %s", rawURL)
	}
	if page.Redirect != "" {
		next, ok := f.pages[page.Redirect]
		if !ok {
			return Observation{}, fmt.Errorf("fake: redirect target %s is not a page", page.Redirect)
		}
		return observationOf(page.Redirect, next), nil
	}
	return observationOf(rawURL, page), nil
}

func observationOf(rawURL string, page FakePage) Observation {
	links := append([]string(nil), page.Links...)
	if links == nil {
		links = []string{}
	}
	return Observation{URL: rawURL, Title: page.Title, Text: page.Text, Links: links}
}
