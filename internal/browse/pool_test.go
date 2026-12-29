package browse

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeFactory counts the sessions it opens and keeps the last ones around so a
// test can assert they were closed.
type fakeFactory struct {
	opened int
	last   []*FakeSession
	err    error
}

func (f *fakeFactory) new(ctx context.Context) (Session, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.opened++
	sess := NewFakeSession(guidePages())
	f.last = append(f.last, sess)
	return sess, nil
}

func testPool(t *testing.T, max int, factory SessionFactory) *Pool {
	t.Helper()
	pool, err := NewPool(PoolConfig{
		Caps:        Caps{MaxSteps: 4, Budget: time.Minute, MaxBytes: 1 << 20},
		Guard:       publicGuard(),
		MaxSessions: max,
		NewSession:  factory,
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

func TestPoolBoundsConcurrentSessions(t *testing.T) {
	factory := &fakeFactory{}
	pool := testPool(t, 1, factory.new)
	ctx := context.Background()

	first, err := pool.Runner(ctx)
	if err != nil {
		t.Fatalf("first Runner: %v", err)
	}
	if _, err := first.Open(ctx, "https://docs.example/guide"); err != nil {
		t.Fatalf("Open: %v", err)
	}

	// A second session waits for a slot; with a cancelled context the wait ends
	// with a typed error instead of a hang.
	blockedCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := pool.Runner(blockedCtx); !errors.Is(err, ErrSessionLimit) {
		t.Fatalf("second Runner error = %v, want ErrSessionLimit", err)
	}

	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	second, err := pool.Runner(ctx)
	if err != nil {
		t.Fatalf("Runner after release: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if factory.opened != 2 {
		t.Fatalf("factory opened %d sessions, want 2", factory.opened)
	}
	if pool.Active() != 0 {
		t.Fatalf("active = %d, want 0", pool.Active())
	}
}

func TestPoolCloseClosesLiveSessions(t *testing.T) {
	factory := &fakeFactory{}
	pool, err := NewPool(PoolConfig{
		Caps:        DefaultCaps(),
		Guard:       publicGuard(),
		MaxSessions: 2,
		NewSession:  factory.new,
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	ctx := context.Background()
	first, err := pool.Runner(ctx)
	if err != nil {
		t.Fatalf("Runner: %v", err)
	}
	second, err := pool.Runner(ctx)
	if err != nil {
		t.Fatalf("Runner: %v", err)
	}
	if pool.Active() != 2 {
		t.Fatalf("active = %d, want 2", pool.Active())
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("Pool.Close: %v", err)
	}
	if pool.Active() != 0 {
		t.Fatalf("active after close = %d", pool.Active())
	}
	for i, sess := range factory.last {
		if !sess.Closed() {
			t.Fatalf("session %d was not closed by Pool.Close", i)
		}
	}
	// Both runners are already closed: their deferred Close must not panic or
	// release a second slot.
	_ = first.Close()
	_ = second.Close()
	if _, err := pool.Runner(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("Runner after pool close error = %v, want ErrClosed", err)
	}
}

func TestPoolReleasesSlotWhenTheFactoryFails(t *testing.T) {
	factory := &fakeFactory{err: errors.New("browser is down")}
	pool := testPool(t, 1, factory.new)
	if _, err := pool.Runner(context.Background()); err == nil {
		t.Fatal("factory failure was swallowed")
	}
	if pool.Active() != 0 {
		t.Fatalf("active = %d after a failed factory, want 0", pool.Active())
	}
	factory.err = nil
	runner, err := pool.Runner(context.Background())
	if err != nil {
		t.Fatalf("Runner after a failed attempt: %v", err)
	}
	_ = runner.Close()
}

func TestPoolRejectsBadConfig(t *testing.T) {
	cases := map[string]PoolConfig{
		"no guard":   {Caps: DefaultCaps(), NewSession: (&fakeFactory{}).new},
		"no factory": {Caps: DefaultCaps(), Guard: publicGuard()},
		"bad caps":   {Caps: Caps{MaxSteps: 500}, Guard: publicGuard(), NewSession: (&fakeFactory{}).new},
		"too many":   {Caps: DefaultCaps(), Guard: publicGuard(), MaxSessions: 99, NewSession: (&fakeFactory{}).new},
	}
	for name, cfg := range cases {
		if _, err := NewPool(cfg); err == nil {
			t.Fatalf("%s: expected a refusal", name)
		}
	}
}

func TestPoolUsesDefaultMaxSessions(t *testing.T) {
	pool := testPool(t, 0, (&fakeFactory{}).new)
	// A zero MaxSessions means the documented default, not "unlimited".
	if got := cap(pool.sem); got != DefaultMaxSessions {
		t.Fatalf("max sessions = %d, want %d", got, DefaultMaxSessions)
	}
}
