package browse

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
)

// Caps are the hard ceilings of one browsing session. Every zero field is
// replaced by its default by WithDefaults, so a caller that only cares about one
// cap can set that one and leave the rest.
type Caps struct {
	// MaxSteps caps agent actions in one session. An action is one call to
	// Open, Click, Read or Screenshot: a click that navigates is still one step.
	// A step refused before the browser is touched (scheme, host, address,
	// step cap, budget) is not charged.
	MaxSteps int
	// Budget is the wall clock of the whole session, measured from the first
	// Open. It is enforced twice: as a check before each step and as the
	// deadline of the context the browser call runs under.
	Budget time.Duration
	// MaxBytes caps the text of one observation. Longer text is truncated on a
	// UTF-8 boundary and flagged, never silently dropped.
	MaxBytes int
	// AllowedHosts is the set of hostnames a session may navigate to. Empty
	// means "the seed URL's host", which is what a research agent wants: follow
	// the links of the page it was given, not the open web. Entries are compared
	// case-insensitively and match exactly; there are no subdomain wildcards,
	// because "example.com" must not silently authorise "evil.example.com".
	AllowedHosts []string
}

// Cap defaults and bounds. They are exported so the API layer and the docs can
// quote the same numbers the parser enforces.
const (
	DefaultMaxSteps = 12
	DefaultBudget   = 45 * time.Second
	DefaultMaxBytes = 2 << 20

	MinMaxSteps = 1
	MaxMaxSteps = 50

	MinBudget = 5 * time.Second
	MaxBudget = 5 * time.Minute

	MinMaxBytes        = 1 << 10     // 1 KiB: below this an observation is useless
	MaxMaxBytes        = 8 * 1 << 20 // 8 MiB
	DefaultMaxSessions = 2           // BROWSE_MAX_SESSIONS
	MaxMaxSessions     = 32          // past this the tabs, not the agent, are the limit
)

// DefaultCaps returns the caps used when nothing is configured.
func DefaultCaps() Caps {
	return Caps{MaxSteps: DefaultMaxSteps, Budget: DefaultBudget, MaxBytes: DefaultMaxBytes}
}

// WithDefaults fills zero fields with their defaults and normalises the host
// allowlist (trimmed, lowercased, deduplicated, order preserved). A zero field
// means "unset"; a negative or out-of-range value is left alone so Validate can
// refuse it instead of quietly clamping a typo into something that works.
func (c Caps) WithDefaults() Caps {
	if c.MaxSteps == 0 {
		c.MaxSteps = DefaultMaxSteps
	}
	if c.Budget == 0 {
		c.Budget = DefaultBudget
	}
	if c.MaxBytes == 0 {
		c.MaxBytes = DefaultMaxBytes
	}
	if len(c.AllowedHosts) > 0 {
		hosts := make([]string, 0, len(c.AllowedHosts))
		seen := make(map[string]struct{}, len(c.AllowedHosts))
		for _, raw := range c.AllowedHosts {
			h := NormalizeHost(raw)
			if h == "" {
				continue
			}
			if _, dup := seen[h]; dup {
				continue
			}
			seen[h] = struct{}{}
			hosts = append(hosts, h)
		}
		c.AllowedHosts = hosts
	}
	return c
}

// WithHosts returns a copy of the caps with a different allowlist.
func (c Caps) WithHosts(hosts ...string) Caps {
	c.AllowedHosts = append([]string(nil), hosts...)
	return c.WithDefaults()
}

// Validate reports every out-of-range field at once. The messages name the
// environment variable, because the only caller that can fix them is a human
// reading a startup failure.
func (c Caps) Validate() error {
	var errs []error
	if c.MaxSteps < MinMaxSteps || c.MaxSteps > MaxMaxSteps {
		errs = append(errs, fmt.Errorf("BROWSE_MAX_STEPS must be within [%d,%d], got %d", MinMaxSteps, MaxMaxSteps, c.MaxSteps))
	}
	if c.Budget < MinBudget || c.Budget > MaxBudget {
		errs = append(errs, fmt.Errorf("BROWSE_BUDGET must be within [%s,%s], got %s", MinBudget, MaxBudget, c.Budget))
	}
	if c.MaxBytes < MinMaxBytes || c.MaxBytes > MaxMaxBytes {
		errs = append(errs, fmt.Errorf("BROWSE_MAX_BYTES must be within [%d,%d], got %d", MinMaxBytes, MaxMaxBytes, c.MaxBytes))
	}
	for _, host := range c.AllowedHosts {
		if err := ValidateHostEntry(host); err != nil {
			errs = append(errs, fmt.Errorf("BROWSE_ALLOWED_HOSTS entry %q: %w", host, err))
		}
	}
	return errors.Join(errs...)
}

// ValidateHostEntry checks one allowlist entry. Entries are hostnames: a scheme,
// a port or a path would be a second, weaker representation of the same URL.
//
// It mirrors config's own check, because a typo in .env should fail startup and
// a bad Caps value should fail construction, and browse imports config rather
// than the other way round.
func ValidateHostEntry(entry string) error {
	switch {
	case entry == "":
		return errors.New("empty entry")
	case strings.Contains(entry, "://"):
		return errors.New("must be a hostname, not a URL")
	case strings.ContainsAny(entry, "/?#@ \t"):
		return errors.New("must be a hostname without path, credentials or spaces")
	case strings.Contains(entry, ":"):
		return errors.New("must be a hostname without a port")
	case strings.Contains(entry, "*"):
		return errors.New("wildcards are not supported; list each host")
	}
	return nil
}

// CapsFromConfig maps the BROWSE_* settings onto Caps. It is the only place that
// knows the config field names, so the wiring code stays a one-liner.
func CapsFromConfig(cfg *config.Config) Caps {
	if cfg == nil {
		return DefaultCaps()
	}
	return Caps{
		MaxSteps:     cfg.BrowseMaxSteps,
		Budget:       cfg.BrowseBudget,
		MaxBytes:     int(cfg.BrowseMaxBytes),
		AllowedHosts: append([]string(nil), cfg.BrowseAllowedHosts...),
	}.WithDefaults()
}

// NormalizeHost lowercases a hostname and drops a trailing root dot, so
// "Example.COM." and "example.com" are the same entry.
func NormalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

// hostList renders the allowlist for an error message, deterministically.
func hostList(hosts map[string]struct{}) string {
	if len(hosts) == 0 {
		return "none"
	}
	out := make([]string, 0, len(hosts))
	for h := range hosts {
		out = append(out, h)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}
