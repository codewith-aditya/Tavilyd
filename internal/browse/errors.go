package browse

import "errors"

// Denials. Every refusal wraps one of these with the detail a research log line
// needs ("host not allowed: example.com (allowlist: example.org)"), so a caller
// can both branch on the reason and log the sentence:
//
//	if errors.Is(err, browse.ErrHostBlocked) { log("skipped: %v", err) }
//
// These are values rather than a struct because the interesting decision in a
// research loop is "retry, stop, or log and try the next link", which is exactly
// what errors.Is answers.
var (
	// ErrStepLimit means the session already used Caps.MaxSteps actions.
	ErrStepLimit = errors.New("browse: step limit reached")
	// ErrBudget means the session's wall-clock budget (Caps.Budget) is spent.
	ErrBudget = errors.New("browse: time budget exhausted")
	// ErrHostBlocked means the destination host is outside the allowlist.
	ErrHostBlocked = errors.New("browse: host not allowed")
	// ErrScheme means the URL is not http(s): file:, data:, javascript:,
	// about: and chrome: URLs never reach the browser.
	ErrScheme = errors.New("browse: scheme not allowed")
	// ErrSSRF means the SSRF guard refused the destination address: loopback,
	// private, link-local, a cloud metadata endpoint, or a name that resolves to
	// one. It is the same guard, with the same allowlist, that the extractor
	// dials through.
	ErrSSRF = errors.New("browse: destination blocked by the ssrf guard")
	// ErrInvalidURL means the target is not an absolute URL a browser can open.
	ErrInvalidURL = errors.New("browse: invalid url")
	// ErrBlockedAction means the page tried something the runtime refuses: a
	// form submission, a non-GET navigation, a download, or a popup.
	ErrBlockedAction = errors.New("browse: action blocked")
	// ErrTooLarge means a capture exceeded Caps.MaxBytes.
	ErrTooLarge = errors.New("browse: capture exceeds byte cap")
	// ErrSessionLimit means BROWSE_MAX_SESSIONS sessions are already open.
	ErrSessionLimit = errors.New("browse: no free session slot")
	// ErrClosed means the session or pool was already closed.
	ErrClosed = errors.New("browse: closed")
)

// DenialKind names the rule that refused a step, as a stable field for a research
// log line: log.Warn("browse step denied", "reason", browse.DenialKind(err), "error", err).
// It returns "" for a failure that is not a policy denial (a dead browser, a bad
// selector), so the two can be logged differently: a denial is the runtime
// working, a failure is not.
func DenialKind(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrStepLimit):
		return "step_limit"
	case errors.Is(err, ErrBudget):
		return "budget"
	case errors.Is(err, ErrHostBlocked):
		return "host_blocked"
	case errors.Is(err, ErrSSRF):
		return "ssrf"
	case errors.Is(err, ErrScheme):
		return "scheme"
	case errors.Is(err, ErrInvalidURL):
		return "invalid_url"
	case errors.Is(err, ErrBlockedAction):
		return "blocked_action"
	case errors.Is(err, ErrTooLarge):
		return "too_large"
	case errors.Is(err, ErrSessionLimit):
		return "session_limit"
	case errors.Is(err, ErrClosed):
		return "closed"
	default:
		return ""
	}
}

// Denied reports whether err is a policy denial rather than a failure.
func Denied(err error) bool { return DenialKind(err) != "" }
