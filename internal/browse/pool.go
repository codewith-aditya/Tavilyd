package browse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/astralabs/tavilyd/internal/security"
)

// SessionFactory opens the backing browser tab for one session. The context is
// the session's lifetime: cancelling it must close the tab.
type SessionFactory func(ctx context.Context) (Session, error)

// PoolConfig configures the shared session pool.
type PoolConfig struct {
	// Caps are handed to every Runner the pool builds.
	Caps Caps
	// Guard is the SSRF guard every session validates navigations with.
	Guard *security.Guard
	// MaxSessions is BROWSE_MAX_SESSIONS: how many tabs this process may hold
	// open at once. Zero means DefaultMaxSessions.
	MaxSessions int
	// NewSession is required: ChromedpFactory in production, a fake in tests.
	NewSession SessionFactory
	// Log receives per-session debug lines.
	Log *slog.Logger
}

// Pool bounds how much browser this process may use. It exists because the caps
// are per session and the process is not: without a pool, N research jobs mean N
// tabs, and the tabs are what runs out of memory first.
//
// A Pool is safe for concurrent use. The single-threaded rule it enforces is
// per session, not per pool.
type Pool struct {
	caps    Caps
	guard   *security.Guard
	newSess SessionFactory
	log     *slog.Logger
	sem     chan struct{}
	done    chan struct{}

	mu     sync.Mutex
	live   map[*Runner]struct{}
	closed bool
}

// NewPool validates the configuration and builds the pool. It dials nothing.
func NewPool(cfg PoolConfig) (*Pool, error) {
	if cfg.Guard == nil {
		return nil, errors.New("browse: a pool needs the ssrf guard")
	}
	if cfg.NewSession == nil {
		return nil, errors.New("browse: a pool needs a session factory")
	}
	caps := cfg.Caps.WithDefaults()
	if err := caps.Validate(); err != nil {
		return nil, fmt.Errorf("browse: invalid caps: %w", err)
	}
	maxSessions := cfg.MaxSessions
	if maxSessions == 0 {
		maxSessions = DefaultMaxSessions
	}
	if maxSessions < 1 || maxSessions > MaxMaxSessions {
		return nil, fmt.Errorf("browse: BROWSE_MAX_SESSIONS must be within [1,%d], got %d", MaxMaxSessions, maxSessions)
	}
	return &Pool{
		caps: caps, guard: cfg.Guard, newSess: cfg.NewSession, log: cfg.Log,
		sem:  make(chan struct{}, maxSessions),
		done: make(chan struct{}),
		live: make(map[*Runner]struct{}),
	}, nil
}

// Runner opens a browser session and returns the bounded handle for it. It waits
// for a free slot until ctx ends: a research job that has to queue behind two
// other tabs is better served by a short wait than by a failure, and the job's
// own deadline bounds the wait.
//
// The context is also the browser's lifetime. Pass the job's context, not a
// per-call timeout, and Close the returned Runner when the job ends.
func (p *Pool) Runner(ctx context.Context) (*Runner, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: waited for a free tab: %w", ErrSessionLimit, ctx.Err())
	case <-p.done:
		return nil, fmt.Errorf("%w: pool is closed", ErrClosed)
	}

	fail := func(err error) (*Runner, error) {
		<-p.sem
		return nil, err
	}
	// A slot may have been free while the job was already cancelled, or the pool may
	// have closed between the select and here. Check before dialing a tab.
	if err := ctx.Err(); err != nil {
		return fail(fmt.Errorf("%w: %w", ErrSessionLimit, err))
	}
	select {
	case <-p.done:
		return fail(fmt.Errorf("%w: pool is closed", ErrClosed))
	default:
	}
	sess, err := p.newSess(ctx)
	if err != nil {
		return fail(err)
	}
	runner, err := NewRunner(sess, p.caps, p.guard, WithLogger(p.log))
	if err != nil {
		_ = sess.Close()
		return fail(err)
	}
	runner.release = func() {
		<-p.sem
		p.mu.Lock()
		delete(p.live, runner)
		p.mu.Unlock()
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = runner.Close()
		return nil, fmt.Errorf("%w: pool is closed", ErrClosed)
	}
	p.live[runner] = struct{}{}
	p.mu.Unlock()
	return runner, nil
}

// Active is how many sessions are open right now.
func (p *Pool) Active() int { return len(p.sem) }

// Caps returns the pool's caps after defaults were applied.
func (p *Pool) Caps() Caps { return p.caps }

// Close closes every session the pool is holding and refuses new ones. A caller
// that already deferred Runner.Close is unaffected: Close is idempotent.
func (p *Pool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	close(p.done)
	live := make([]*Runner, 0, len(p.live))
	for r := range p.live {
		live = append(live, r)
	}
	p.mu.Unlock()

	var errs []error
	for _, r := range live {
		if err := r.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
