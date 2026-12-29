package browse

import (
	"context"
	"time"

	"github.com/astralabs/tavilyd/internal/security"
)

// StepKind labels the action that produced an observation, so a research
// transcript can be replayed ("open", "click", "read").
type StepKind string

// Step kinds. Each one is also one unit of Caps.MaxSteps.
const (
	StepOpen  StepKind = "open"
	StepClick StepKind = "click"
	StepRead  StepKind = "read"
)

// String implements fmt.Stringer.
func (k StepKind) String() string { return string(k) }

// Observation is what one action returned: the page the session is on, the text
// the agent gets to read, and what the runtime had to do to it.
//
// Text is truncated to Caps.MaxBytes (Truncated says so) and Injection is set
// when security.ScanInjection found an attempt to steer the model in the text the
// agent is about to read. The report names the patterns, never the payload.
type Observation struct {
	URL       string              `json:"url"`
	Title     string              `json:"title"`
	Text      string              `json:"text"`
	Links     []string            `json:"links,omitempty"`
	StepKind  StepKind            `json:"step_kind"`
	Step      int                 `json:"step"`
	Elapsed   time.Duration       `json:"elapsed_ns"`
	Truncated bool                `json:"truncated,omitempty"`
	Injection *security.Injection `json:"injection,omitempty"`
}

// Session is one browser view. A Session trusts its caller to have validated the
// URL: it validates again at the network layer for the Chromium implementation,
// but the authoritative decision is Policy's, made by Runner. The reason for the
// split is that a Session reads like the browser it drives, while the caps and
// the SSRF budget belong to one caller's turn.
//
// Implementations must not persist cookies across sessions and must not carry
// credentials: every session starts clean.
type Session interface {
	// Open navigates to url and returns the rendered page.
	Open(ctx context.Context, url string) (Observation, error)
	// Click clicks the first element matching selector and returns the page
	// that results from it, which may be the same page.
	Click(ctx context.Context, selector string) (Observation, error)
	// Read returns the text of the first element matching selector, or the
	// whole page when selector is empty.
	Read(ctx context.Context, selector string) (Observation, error)
	// Screenshot captures the visible page as PNG bytes.
	Screenshot(ctx context.Context) ([]byte, error)
	// Close releases the tab. It is safe to call more than once.
	Close() error
}

// LogAttrs returns the observation as slog key/value pairs, so a research log
// line carries the step, the URL and the verdicts without a per-call struct.
func (o Observation) LogAttrs() []any {
	attrs := []any{
		"url", o.URL, "step", o.Step, "step_kind", string(o.StepKind),
		"elapsed_ms", o.Elapsed.Milliseconds(), "chars", len(o.Text),
	}
	if o.Truncated {
		attrs = append(attrs, "truncated", true)
	}
	if o.Injection != nil {
		attrs = append(attrs, "injection", o.Injection.Matches, "injection_score", o.Injection.Score)
	}
	return attrs
}
