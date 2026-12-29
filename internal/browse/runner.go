package browse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/astralabs/tavilyd/internal/security"
)

// errNoSelector is a caller mistake, not a policy denial: it carries no typed
// error on purpose, so DenialKind stays empty for it.
var errNoSelector = errors.New("browse: click needs a selector")

// Runner is the object a research agent drives. It implements Session itself, so
// the agent cannot reach the browser except through the caps: it holds one
// Session, one Policy and the step count for the session.
//
// Calls are serialised. A tab is a single browser view, not a thread-safe
// resource, and a research loop that clicked twice at once would not know which
// observation belongs to which click. The mutex also makes the step counter and
// the budget check atomic with the browser call they authorise.
type Runner struct {
	sess Session
	pol  *Policy
	log  *slog.Logger

	mu      sync.Mutex
	closed  bool
	release func()
}

// NewRunner builds a bounded session around sess. caps are normalised and
// validated here, so an out-of-range BROWSE_* value fails at construction rather
// than on the agent's first step.
func NewRunner(sess Session, caps Caps, guard *security.Guard, opts ...Option) (*Runner, error) {
	if sess == nil {
		return nil, errors.New("browse: nil session")
	}
	pol, err := NewPolicy(caps, guard, opts...)
	if err != nil {
		return nil, err
	}
	return &Runner{sess: sess, pol: pol, log: pol.log}, nil
}

// Policy returns the policy this runner enforces, for logging and for tests.
func (r *Runner) Policy() *Policy { return r.pol }

// Steps returns how many actions were charged so far.
func (r *Runner) Steps() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pol.Steps()
}

// Remaining is the wall clock left in this session.
func (r *Runner) Remaining() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pol.Remaining()
}

// Open navigates to rawURL. The URL is checked against the scheme, the host
// allowlist and the SSRF guard before the browser is touched, and the URL the
// browser actually landed on is checked again afterwards, which is how a redirect
// to an internal address is caught.
func (r *Runner) Open(ctx context.Context, rawURL string) (Observation, error) {
	return r.step(ctx, StepOpen, func(valCtx context.Context, p *Policy) (string, error) {
		target, err := p.SeedTarget(valCtx, rawURL)
		if err != nil {
			return "", err
		}
		return target.URL.String(), nil
	}, func(callCtx context.Context, arg string) (Observation, error) {
		return r.sess.Open(callCtx, arg)
	})
}

// Click clicks selector and returns the page that results from it.
func (r *Runner) Click(ctx context.Context, selector string) (Observation, error) {
	return r.step(ctx, StepClick, func(_ context.Context, _ *Policy) (string, error) {
		if strings.TrimSpace(selector) == "" {
			return "", errNoSelector
		}
		return selector, nil
	}, func(callCtx context.Context, sel string) (Observation, error) {
		return r.sess.Click(callCtx, sel)
	})
}

// Read returns the text of selector, or the whole page when selector is empty.
// It does not navigate, but it is still a step: reading is what the agent spends
// its budget on.
func (r *Runner) Read(ctx context.Context, selector string) (Observation, error) {
	return r.step(ctx, StepRead, func(context.Context, *Policy) (string, error) {
		return selector, nil
	}, func(callCtx context.Context, sel string) (Observation, error) {
		return r.sess.Read(callCtx, sel)
	})
}

// Screenshot captures the visible page. It counts as a step (it is browser work
// the agent asked for) and its output is capped by Caps.MaxBytes, because an
// unbounded capture is an unbounded allocation in the caller.
func (r *Runner) Screenshot(ctx context.Context) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.usable(); err != nil {
		return nil, err
	}
	if _, err := r.pol.BeginStep(); err != nil {
		return nil, err
	}
	callCtx, cancel := r.callCtx(ctx)
	defer cancel()
	shot, err := r.sess.Screenshot(callCtx)
	if err != nil {
		return nil, r.failure(err)
	}
	if len(shot) > r.pol.Caps().MaxBytes {
		return nil, fmt.Errorf("%w: screenshot is %d bytes, cap is %d", ErrTooLarge, len(shot), r.pol.Caps().MaxBytes)
	}
	return shot, nil
}

// Close releases the tab and, when the runner came from a Pool, its slot. It is
// safe to call more than once.
func (r *Runner) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	sess, release := r.sess, r.release
	r.mu.Unlock()

	err := sess.Close()
	if release != nil {
		release()
	}
	return err
}

// step is the one path every agent action takes: check the budget, validate the
// argument, charge the step, run the browser call under the budget deadline, then
// judge what came back. Keeping it in one place is what makes the caps
// unavoidable.
func (r *Runner) step(ctx context.Context, kind StepKind, prepare func(context.Context, *Policy) (string, error), call func(context.Context, string) (Observation, error)) (Observation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.usable(); err != nil {
		return Observation{}, err
	}
	// The budget is checked before validation, so a spent session says so even
	// though validation is the step that would otherwise fail first (a DNS
	// lookup that outlived the budget would arrive as a resolve error).
	if err := r.pol.checkBudget(); err != nil {
		return Observation{}, err
	}
	callCtx, cancel := r.callCtx(ctx)
	defer cancel()
	arg, err := prepare(callCtx, r.pol)
	if err != nil {
		return Observation{}, err
	}
	step, err := r.pol.BeginStep()
	if err != nil {
		return Observation{}, err
	}
	started := r.pol.now()
	obs, err := call(callCtx, arg)
	if err != nil {
		return Observation{}, r.failure(err)
	}
	return r.finish(ctx, kind, step, started, obs)
}

// finish applies everything that happens to a successful observation, in one
// place so an observation can never reach the agent unvalidated, untruncated or
// unannotated: the URL is re-checked (redirects and script navigations land
// here), the text is cut to Caps.MaxBytes, and the injection report is attached
// to the text the agent is about to read.
func (r *Runner) finish(ctx context.Context, kind StepKind, step int, started time.Time, obs Observation) (Observation, error) {
	if obs.URL != "" {
		final, err := r.pol.ValidateNavigation(ctx, obs.URL)
		if err != nil {
			return Observation{}, err
		}
		obs.URL = final
	}
	obs.StepKind = kind
	obs.Step = step
	obs.Text, obs.Truncated = r.pol.Truncate(obs.Text)
	obs.Injection = r.pol.Annotate(obs.Text)
	obs.Elapsed = r.pol.elapsed(started)
	if r.log != nil {
		r.log.Debug("browse step", obs.LogAttrs()...)
	}
	return obs, nil
}

// failure turns a browser error into the most useful error for the log. When the
// wall clock is what killed the call, ErrBudget is the truth and the context
// error is the symptom, so both are kept (errors.Is matches either).
func (r *Runner) failure(err error) error {
	if err == nil {
		return nil
	}
	if budgetErr := r.pol.checkBudget(); budgetErr != nil {
		return errors.Join(budgetErr, err)
	}
	return err
}

// usable reports whether the runner may still be used.
func (r *Runner) usable() error {
	if r.closed {
		return fmt.Errorf("browse: step after close: %w", ErrClosed)
	}
	if r.sess == nil {
		return fmt.Errorf("browse: nil session: %w", ErrClosed)
	}
	return nil
}

// callCtx bounds one browser call by the session's wall clock. The budget is
// enforced here and not only in BeginStep: a step that starts with a second left
// must not be allowed to run for thirty.
func (r *Runner) callCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := r.pol.deadline()
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, deadline)
}
