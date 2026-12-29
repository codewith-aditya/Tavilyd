package browse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/astralabs/tavilyd/internal/security"
)

// settings are the injectable pieces shared by Policy and Runner.
type settings struct {
	now func() time.Time
	log *slog.Logger
}

// Option customises a Policy (and, through it, a Runner).
type Option func(*settings)

// WithClock replaces time.Now. Tests use it to expire a budget without sleeping;
// production never needs it.
func WithClock(now func() time.Time) Option {
	return func(s *settings) {
		if now != nil {
			s.now = now
		}
	}
}

// WithLogger attaches a logger for per-step debug lines.
func WithLogger(log *slog.Logger) Option {
	return func(s *settings) {
		if log != nil {
			s.log = log
		}
	}
}

func newSettings(opts []Option) settings {
	s := settings{now: time.Now}
	for _, o := range opts {
		o(&s)
	}
	return s
}

// Policy enforces Caps for one session. It answers four questions and nothing
// else: may this step happen at all (steps, wall clock), where may the session
// go (scheme, host allowlist, SSRF guard), how much text may come back, and does
// that text look like an injected instruction. Runner calls it around every
// browser action; tests call it directly, which is why the interesting security
// properties here do not need a browser to prove.
//
// A Policy is not safe for concurrent use. Runner serialises its calls, and a
// browsing session is one tab, so serialisation is the correct model rather than
// a lock held for convenience.
type Policy struct {
	caps  Caps
	guard *security.Guard
	now   func() time.Time
	log   *slog.Logger

	started time.Time
	steps   int
	hosts   map[string]struct{}
	seeded  bool
}

// NewPolicy builds a policy for one session. A guard is required: without it the
// policy could not answer "is this address internal", and a browsing runtime that
// guesses is worse than one that refuses to start.
func NewPolicy(caps Caps, guard *security.Guard, opts ...Option) (*Policy, error) {
	if guard == nil {
		return nil, errors.New("browse: a policy needs the ssrf guard")
	}
	caps = caps.WithDefaults()
	if err := caps.Validate(); err != nil {
		return nil, fmt.Errorf("browse: invalid caps: %w", err)
	}
	s := newSettings(opts)
	p := &Policy{
		caps:  caps,
		guard: guard,
		now:   s.now,
		log:   s.log,
		hosts: make(map[string]struct{}, len(caps.AllowedHosts)),
	}
	for _, host := range caps.AllowedHosts {
		p.hosts[NormalizeHost(host)] = struct{}{}
	}
	p.started = p.now()
	return p, nil
}

// Caps returns the caps this policy enforces, after defaults were applied.
func (p *Policy) Caps() Caps { return p.caps }

// Steps returns how many actions have been charged so far.
func (p *Policy) Steps() int { return p.steps }

// Started is when the session's wall clock began.
func (p *Policy) Started() time.Time { return p.started }

// Remaining is the wall clock left before the budget is spent, never negative.
func (p *Policy) Remaining() time.Duration {
	if p.caps.Budget <= 0 {
		return 0
	}
	left := p.caps.Budget - p.now().Sub(p.started)
	if left < 0 {
		return 0
	}
	return left
}

// deadline is the absolute instant the budget runs out.
func (p *Policy) deadline() time.Time { return p.started.Add(p.caps.Budget) }

// elapsed is used for Observation.Elapsed; it goes through the injected clock so
// a test can assert the number rather than a range.
func (p *Policy) elapsed(since time.Time) time.Duration {
	if p.now == nil || since.IsZero() {
		return 0
	}
	if d := p.now().Sub(since); d > 0 {
		return d
	}
	return 0
}

// checkBudget reports ErrBudget once the wall clock is spent. A zero budget is
// treated as unset by WithDefaults, so this always has a positive budget.
func (p *Policy) checkBudget() error {
	if p.caps.Budget <= 0 {
		return nil
	}
	spent := p.now().Sub(p.started)
	if spent >= p.caps.Budget {
		return fmt.Errorf("%w: %s of %s used", ErrBudget, spent.Round(time.Millisecond), p.caps.Budget)
	}
	return nil
}

// BeginStep charges one action against the step cap and the budget and returns
// the 1-based step number. A step refused here is not charged, so a caller that
// retries with a valid URL after a denial has not lost a step to it; a step that
// fails after the browser was driven is charged, because it cost what a step
// costs.
func (p *Policy) BeginStep() (int, error) {
	if err := p.checkBudget(); err != nil {
		return 0, err
	}
	if p.steps >= p.caps.MaxSteps {
		return 0, fmt.Errorf("%w: %d of %d steps used", ErrStepLimit, p.steps, p.caps.MaxSteps)
	}
	p.steps++
	return p.steps, nil
}

// Seed locks the session to the host of rawURL when Caps.AllowedHosts is empty.
// Only the first call has an effect: after that the allowlist is the seed host,
// and a session cannot walk itself onto a second host by calling Open again.
func (p *Policy) Seed(rawURL string) error {
	if p.seeded || len(p.caps.AllowedHosts) > 0 {
		return nil
	}
	_, host, err := parseTarget(rawURL)
	if err != nil {
		return err
	}
	p.hosts[host] = struct{}{}
	p.seeded = true
	return nil
}

// SeedTarget is Open's decision: it validates the first URL of a session and,
// when Caps.AllowedHosts is empty, locks the session to that URL's host. The lock
// is taken only after every check passed, so a seed refused by the guard does not
// claim an allowlist the session never used.
func (p *Policy) SeedTarget(ctx context.Context, rawURL string) (*security.Target, error) {
	u, host, err := parseTarget(rawURL)
	if err != nil {
		return nil, err
	}
	seed := !p.seeded && len(p.caps.AllowedHosts) == 0
	if !seed && !p.HostAllowed(host) {
		return nil, hostBlockedErr(host, p.hosts)
	}
	target, err := p.validateAddress(ctx, u, host)
	if err != nil {
		return nil, err
	}
	if seed {
		p.hosts[host] = struct{}{}
		p.seeded = true
	}
	return target, nil
}

// CheckURL decides whether the session may navigate to rawURL, in the order that
// gives the most useful log line: scheme first (a data: URL is not a host
// problem), then the allowlist (cheap, and it names the host the caller probably
// got wrong), then the address (which costs a DNS lookup).
func (p *Policy) CheckURL(ctx context.Context, rawURL string) (*security.Target, error) {
	u, host, err := parseTarget(rawURL)
	if err != nil {
		return nil, err
	}
	if !p.HostAllowed(host) {
		return nil, hostBlockedErr(host, p.hosts)
	}
	return p.validateAddress(ctx, u, host)
}

// validateAddress runs the SSRF guard and keeps "denied" and "unreachable" apart:
// a DNS failure is not a policy decision, and reporting it as one would teach a
// caller to stop retrying a page that is merely unreachable for a moment.
func (p *Policy) validateAddress(ctx context.Context, u *url.URL, host string) (*security.Target, error) {
	target, err := p.guard.ValidateURL(ctx, u.String())
	if err != nil {
		if errors.Is(err, security.ErrBlockedAddress) {
			return nil, fmt.Errorf("%w: %s: %v", ErrSSRF, host, err)
		}
		return nil, fmt.Errorf("browse: resolve %s: %w", host, err)
	}
	return target, nil
}

func hostBlockedErr(host string, hosts map[string]struct{}) error {
	return fmt.Errorf("%w: %s (allowlist: %s)", ErrHostBlocked, host, hostList(hosts))
}

// ValidateNavigation is CheckURL for a navigation the browser already performed:
// a redirect hop, a click, or a page that moved itself with script. It returns
// the URL to publish in the observation. Every step ends with one of these, which
// is what closes the "the browser resolves DNS, not you" gap.
func (p *Policy) ValidateNavigation(ctx context.Context, rawURL string) (string, error) {
	target, err := p.CheckURL(ctx, rawURL)
	if err != nil {
		return "", err
	}
	return target.URL.String(), nil
}

// HostAllowed reports whether host is inside the allowlist.
func (p *Policy) HostAllowed(host string) bool {
	_, ok := p.hosts[NormalizeHost(host)]
	return ok
}

// Hosts returns the allowlist in a stable order, for logging.
func (p *Policy) Hosts() []string {
	out := make([]string, 0, len(p.hosts))
	for h := range p.hosts {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// Truncate cuts text to Caps.MaxBytes on a UTF-8 boundary and reports whether
// anything was dropped. Truncation is deliberate and visible: an agent that gets
// a silently shortened page will draw conclusions from half a document.
func (p *Policy) Truncate(text string) (string, bool) {
	if p.caps.MaxBytes <= 0 || len(text) <= p.caps.MaxBytes {
		return text, false
	}
	cut := p.caps.MaxBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut], true
}

// Annotate returns the injection report for text, or nil when the text is clean.
// Every observation carries one, including the ones that come from clicking a
// link: a page that tries to steer the model must not arrive looking exactly like
// a page that does not.
func (p *Policy) Annotate(text string) *security.Injection {
	report, found := security.ScanInjection(text)
	if !found {
		return nil
	}
	return &report
}

// parseTarget applies the checks that need no network: an absolute http(s) URL
// with a host.
func parseTarget(rawURL string) (*url.URL, string, error) {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return nil, "", fmt.Errorf("%w: empty url", ErrInvalidURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		scheme := u.Scheme
		if scheme == "" {
			scheme = "relative"
		}
		return nil, "", fmt.Errorf("%w: %q (only http and https)", ErrScheme, scheme)
	}
	host := NormalizeHost(u.Hostname())
	if host == "" {
		return nil, "", fmt.Errorf("%w: %q has no host", ErrInvalidURL, raw)
	}
	return u, host, nil
}
