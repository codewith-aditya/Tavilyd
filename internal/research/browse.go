package research

// The browsing phase: the part of the agent loop that opens a page in a real
// browser instead of asking the extractor what it says.
//
// It is a phase, not a tool the model drives: the loop opens up to three of the
// sources it already found, follows up to two same-host links on each page with a
// deterministic policy, and turns the text into ordinary source notes. That keeps
// the model's transcript unchanged (plan/search/read/reflect/write) and keeps the
// caps where they belong - inside internal/browse, which charges every open, read
// and followed link against BROWSE_MAX_STEPS and BROWSE_BUDGET. This file never
// touches a browser directly; it only talks to a browse.Runner.

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/astralabs/tavilyd/internal/browse"
)

// Browsing bounds. The step, byte, wall-clock and session caps live in
// internal/browse (BROWSE_*); these three are the research loop's own budget.
const (
	// browseMaxSources is how many of a job's sources may drive a browser.
	browseMaxSources = 3
	// browseMaxLinks is how many same-host links are followed per source.
	browseMaxLinks = 2
	// browseEvidenceTokens is how much browsed text reaches reflect/write. The
	// prompt layer trims again; this keeps one long page from crowding out the
	// search evidence around it.
	browseEvidenceTokens = 1500
)

// Browser is the browsing runtime a research job may drive: a pool that hands out
// one bounded session per call. *browse.Pool is the production implementation, and
// it is what enforces BROWSE_MAX_SESSIONS; a test can pass anything with the same
// two methods.
//
// A nil Browser means "browsing is not available here" and is not an error: the
// job runs the search-only loop and records why on Job.BrowseFallback.
type Browser interface {
	// Runner waits for a free browser slot, bounded by ctx, and returns a session
	// whose steps and wall clock are charged against the pool's caps. The caller
	// owns it and must Close it.
	Runner(ctx context.Context) (*browse.Runner, error)
	// Caps returns the caps the pool enforces, so the loop can bound a session by
	// the same budget the runner will use.
	Caps() browse.Caps
}

// BrowseStats receives the two process-wide browsing counters. The wiring in
// cmd/server registers them as Prometheus counters; nil is fine, and so is a
// Browser without a stats sink.
type BrowseStats interface {
	// BrowseSteps counts browser actions charged against BROWSE_MAX_STEPS.
	BrowseSteps(n int)
	// BrowseFallback counts one job that asked to browse and got no evidence.
	BrowseFallback()
}

// browsePage is what one session produced: the page it opened and the pages it
// followed, each an already-truncated and already-annotated observation.
type browsePage struct {
	seed     browse.Observation
	followed []browse.Observation
	steps    int
}

// text is the evidence the phase adds: the opened page first, then the followed
// ones, in the order the agent read them.
func (p browsePage) text() string {
	var b strings.Builder
	if t := strings.TrimSpace(p.seed.Text); t != "" {
		b.WriteString(t)
	}
	for _, obs := range p.followed {
		t := strings.TrimSpace(obs.Text)
		if t == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(t)
	}
	return b.String()
}

// browseRound runs the phase once for a job: up to browseMaxSources sources, one
// bounded session each.
//
// It returns the sources discovered by following links (already registered in
// byURL, so the caller only has to append them), the browser steps charged, and
// the reason browsing produced nothing - empty when it produced evidence.
func (e *Engine) browseRound(ctx context.Context, sources []Source, byURL map[string]*Source, nextID *int) (discovered []Source, steps int, fallback string) {
	if e.browser == nil {
		// Asked for and unavailable is still worth saying out loud: an SSE
		// subscriber sees the phase and the reason, not silence.
		e.progress("browsing", "skipped: browser not configured")
		return nil, 0, "browser not configured"
	}
	targets := browseTargets(sources, byURL)
	if len(targets) == 0 {
		e.progress("browsing", "skipped: no http(s) source to open")
		return nil, 0, "no http(s) source to open"
	}
	caps := e.browser.Caps()
	e.progress("browsing", fmt.Sprintf("%d page(s)", len(targets)))

	// One BROWSE_BUDGET for the whole phase, not one per page: browsing must not
	// be able to spend three times the wall clock the operator configured. The
	// job's own deadline is the parent, so a job with less time left keeps its
	// shorter one, and nothing here can extend either.
	phaseCtx, cancel := context.WithTimeout(ctx, caps.Budget)
	defer cancel()

	failures := make([]string, 0, len(targets))
	produced := 0
	for _, target := range targets {
		if phaseCtx.Err() != nil {
			failures = append(failures, "budget")
			break
		}
		page, err := e.browseOne(phaseCtx, caps, target.URL)
		steps += page.steps
		if err != nil {
			reason := browseReason(err)
			e.progress("browsing", "skipped: "+reason)
			failures = append(failures, reason)
			continue
		}
		if strings.TrimSpace(page.text()) == "" {
			e.progress("browsing", "skipped: empty page")
			failures = append(failures, "empty page")
			continue
		}
		produced++
		if cur := byURL[target.URL]; cur != nil {
			attachBrowsedEvidence(cur, page)
		}
		discovered = append(discovered, e.browseDiscovered(page, target, byURL, nextID)...)
	}
	if e.stats != nil {
		if steps > 0 {
			e.stats.BrowseSteps(steps)
		}
		if produced == 0 {
			e.stats.BrowseFallback()
		}
	}
	if produced > 0 {
		return discovered, steps, ""
	}
	if len(failures) == 0 {
		return discovered, steps, "no page read"
	}
	return discovered, steps, failures[0]
}

// browseOne drives one session over one source: open the page, read it, then
// follow up to browseMaxLinks same-host links.
//
// The session is closed before this returns, so a pool slot goes back even when
// the page is refused. Every wall clock involved is nested inside the job's
// context: BROWSE_BUDGET bounds the session, the job's own deadline bounds it
// further, and neither can be extended from here.
func (e *Engine) browseOne(ctx context.Context, caps browse.Caps, seedURL string) (page browsePage, err error) {
	budget := caps.Budget
	if budget <= 0 {
		budget = browse.DefaultBudget
	}
	sessionCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	runner, err := e.browser.Runner(sessionCtx)
	if err != nil {
		return page, err
	}
	defer func() {
		page.steps = runner.Steps()
		if cerr := runner.Close(); cerr != nil && e.log != nil {
			e.log.Debug("browse session close", "error", cerr)
		}
	}()

	obs, err := runner.Open(sessionCtx, seedURL)
	if err != nil {
		return page, err
	}
	if obs.URL == "" {
		obs.URL = seedURL
	}
	page.seed = obs
	e.progress("browsing", "opened "+hostOf(obs.URL))

	// Read is one more step on purpose: Open navigates, Read is the agent asking
	// what the page says, and the transcript is worth the step. A refused Read (a
	// page that navigated away, the step cap) keeps the text Open already
	// captured instead of losing the page.
	if read, rerr := runner.Read(sessionCtx, ""); rerr == nil && strings.TrimSpace(read.Text) != "" {
		if read.URL == "" {
			read.URL = page.seed.URL
		}
		if read.Title == "" {
			read.Title = page.seed.Title
		}
		if read.Injection == nil {
			read.Injection = page.seed.Injection
		}
		page.seed = read
	}

	// Follow the links of the page as Read sees it, which is also the page the
	// allowlist locked onto: a redirect to another host is refused by the runner,
	// so the seed host is the session's host.
	links := page.seed.Links
	if len(links) == 0 {
		links = obs.Links
	}
	for _, link := range pickLinks(page.seed.URL, links, browseMaxLinks) {
		if sessionCtx.Err() != nil {
			break
		}
		linked, lerr := runner.Open(sessionCtx, link)
		if lerr != nil {
			e.progress("browsing", "skipped: "+browseReason(lerr))
			continue
		}
		if linked.URL == "" {
			linked.URL = link
		}
		e.progress("browsing", "opened "+hostOf(linked.URL))
		page.followed = append(page.followed, linked)
	}
	return page, nil
}

// browseDiscovered turns the pages a session followed into sources. They are
// registered in byURL here, so the caller's sync step picks them up with the rest
// of the table.
func (e *Engine) browseDiscovered(page browsePage, seed Source, byURL map[string]*Source, nextID *int) []Source {
	var out []Source
	for _, obs := range page.followed {
		rawURL := strings.TrimSpace(obs.URL)
		text := strings.TrimSpace(obs.Text)
		if rawURL == "" || text == "" || !httpURL(rawURL) {
			continue
		}
		if _, exists := byURL[rawURL]; exists {
			continue
		}
		src := Source{
			ID:    *nextID,
			Title: strings.TrimSpace(obs.Title),
			URL:   rawURL,
			// Half the parent's score: the followed page belongs next to the
			// source it was reached from, not above it.
			Score:     seed.Score * 0.5,
			Notes:     trimToTokens(text, browseEvidenceTokens),
			Read:      true,
			Via:       "browse",
			Injection: obs.Injection,
		}
		if src.Title == "" {
			src.Title = hostOf(rawURL)
		}
		*nextID++
		byURL[src.URL] = &src
		out = append(out, src)
		if e.emit != nil {
			pub := src
			e.emit(Event{Type: "source", Source: &pub})
		}
	}
	return out
}

// browseTargets picks the sources a session may open: http(s) pages, unread ones
// first (they are the ones search/extract could not read), then the rest, by the
// order the table is already in. The cut at browseMaxSources is what keeps a job
// from spending its whole deadline on one round.
func browseTargets(sources []Source, byURL map[string]*Source) []Source {
	var unread, read []Source
	seen := make(map[string]bool, len(sources))
	for _, s := range sources {
		cur := byURL[s.URL]
		if cur == nil || seen[cur.URL] || !httpURL(cur.URL) {
			continue
		}
		seen[cur.URL] = true
		if strings.TrimSpace(cur.Notes) == "" {
			unread = append(unread, *cur)
			continue
		}
		read = append(read, *cur)
	}
	out := append(unread, read...)
	if len(out) > browseMaxSources {
		out = out[:browseMaxSources]
	}
	return out
}

// attachBrowsedEvidence hangs the browser's text on an existing source.
//
// A page the extractor already read keeps its notes: those were distilled for the
// question, and appending a second copy would push other evidence out of the
// prompt. What browse adds in that case is the provenance (Via) and the injection
// report, which only a rendered page can produce.
func attachBrowsedEvidence(cur *Source, page browsePage) {
	text := trimToTokens(strings.TrimSpace(page.text()), browseEvidenceTokens)
	if text == "" {
		return
	}
	if strings.TrimSpace(cur.Notes) == "" {
		cur.Notes = text
		// The evidence came from the browser, so say so: a caller reading the
		// source table can tell which pages the agent actually opened.
		cur.Via = "browse"
	}
	cur.Read = true
	if page.seed.Injection != nil {
		cur.Injection = page.seed.Injection
	}
}

// pickLinks chooses the links to follow from one page, deterministically: links
// that read like a next page, a docs section or a page number come first, then
// shallower paths, then the URL itself, so two runs pick the same links.
//
// Only same-host http(s) links are candidates. Assets, sign-in flows, carts and
// the page itself are dropped before scoring, because "follow the docs" must not
// mean "download the logo".
func pickLinks(pageURL string, links []string, max int) []string {
	if max <= 0 {
		return nil
	}
	pageHost := hostOf(pageURL)
	seen := map[string]bool{normalizeLink(pageURL): true}
	type candidate struct {
		url   string
		score int
		depth int
	}
	candidates := make([]candidate, 0, len(links))
	for _, raw := range links {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		if host := browse.NormalizeHost(u.Hostname()); host == "" || host != pageHost {
			continue
		}
		key := normalizeLink(raw)
		if seen[key] || !contentLink(u) {
			continue
		}
		seen[key] = true
		candidates = append(candidates, candidate{url: raw, score: linkScore(u), depth: pathDepth(u)})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		if candidates[i].depth != candidates[j].depth {
			return candidates[i].depth < candidates[j].depth
		}
		return candidates[i].url < candidates[j].url
	})
	if len(candidates) > max {
		candidates = candidates[:max]
	}
	picked := make([]string, 0, len(candidates))
	for _, c := range candidates {
		picked = append(picked, c.url)
	}
	return picked
}

// linkHints scores the path segments that usually mean "more of the same
// document": a next page, a documentation section, a reference.
var linkHints = map[string]int{
	"next": 6, "documentation": 5, "docs": 4, "doc": 3, "guide": 3,
	"manual": 3, "tutorial": 3, "reference": 3, "page": 3, "getting-started": 2,
	"api": 2, "overview": 2, "chapter": 2, "article": 2, "learn": 2, "start": 1,
}

// linkSuffixes are never content.
var linkSuffixes = []string{
	".png", ".jpg", ".jpeg", ".gif", ".svg", ".webp", ".ico", ".css", ".js",
	".json", ".xml", ".zip", ".gz", ".tar", ".pdf", ".mp3", ".mp4", ".webm",
	".woff", ".woff2", ".ttf", ".rss", ".atom",
}

// linkSegments are navigation chrome: following a sign-in flow with no
// credentials gets a login page, and a cart is not evidence.
var linkSegments = map[string]struct{}{
	"login": {}, "logout": {}, "signin": {}, "signout": {}, "signup": {},
	"register": {}, "cart": {}, "checkout": {}, "account": {}, "settings": {},
	"preferences": {}, "subscribe": {}, "pricing": {}, "contact": {},
	"privacy": {}, "terms": {}, "cookie": {}, "cookies": {}, "imprint": {},
}

func contentLink(u *url.URL) bool {
	lower := strings.ToLower(u.Path)
	for _, suffix := range linkSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return false
		}
	}
	for _, seg := range strings.Split(lower, "/") {
		if _, skip := linkSegments[seg]; skip {
			return false
		}
	}
	return true
}

func linkScore(u *url.URL) int {
	score := 0
	for _, seg := range strings.Split(strings.ToLower(strings.Trim(u.Path, "/")), "/") {
		if n, ok := linkHints[seg]; ok {
			score += n
		}
		// "page-2", "page_2", "page2": a numbered continuation.
		if rest, ok := strings.CutPrefix(seg, "page"); ok {
			if _, err := strconv.Atoi(strings.TrimLeft(rest, "-_")); err == nil && rest != "" {
				score += 3
			}
		}
	}
	return score
}

func pathDepth(u *url.URL) int {
	depth := 0
	for _, seg := range strings.Split(u.Path, "/") {
		if strings.TrimSpace(seg) != "" {
			depth++
		}
	}
	return depth
}

// normalizeLink is the dedupe key: scheme-insensitive (http and https on one host
// are the same page), fragment-free, trailing-slash-insensitive, query preserved.
func normalizeLink(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return strings.ToLower(strings.TrimSpace(raw))
	}
	return browse.NormalizeHost(u.Hostname()) + strings.TrimSuffix(u.EscapedPath(), "/") + "?" + u.Query().Encode()
}

// hostOf names a URL for a progress event: the host, or "page" when the URL has
// none.
func hostOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "page"
	}
	if host := browse.NormalizeHost(u.Hostname()); host != "" {
		return host
	}
	return "page"
}

func httpURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

// browseReason is one short, stable phrase for a refused or failed step: the
// runtime's denial kind when there is one ("host_blocked", "budget", ...), the
// error text otherwise. It is what a "skipped: ..." event and BrowseFallback
// carry, so both stay readable in a stream and in a stored job.
func browseReason(err error) string {
	if err == nil {
		return "unknown"
	}
	if kind := browse.DenialKind(err); kind != "" {
		return kind
	}
	msg := strings.TrimSpace(err.Error())
	if i := strings.IndexByte(msg, '\n'); i > 0 {
		msg = msg[:i]
	}
	if len(msg) > 120 {
		msg = msg[:120]
	}
	if msg == "" {
		return "unknown"
	}
	return msg
}
