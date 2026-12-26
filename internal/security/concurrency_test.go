package security

// Tests for the per-caller concurrency cap.
//
// The properties that matter are all about edges: the cap must be exact (limit+1
// fails, not limit-1), it must be per key (a noisy caller cannot starve a quiet
// one), the release must be safe to call twice, and the bookkeeping must forget a
// caller that stopped working. Anything else is an optimisation.

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestConcurrencyCapIsExact(t *testing.T) {
	c := NewConcurrency(3)
	if !c.Enabled() || c.Limit() != 3 {
		t.Fatalf("Enabled=%v Limit=%d, want true/3", c.Enabled(), c.Limit())
	}

	releases := make([]func(), 0, 3)
	for i := 1; i <= 3; i++ {
		release, inUse, ok := c.TryAcquire("key-a")
		if !ok {
			t.Fatalf("acquire %d of 3 was refused", i)
		}
		if inUse != i {
			t.Fatalf("acquire %d reported inUse=%d", i, inUse)
		}
		releases = append(releases, release)
	}

	// The cap is inclusive: the fourth must be refused, and it must say how many
	// are running so the response can tell the caller why.
	release, inUse, ok := c.TryAcquire("key-a")
	if ok {
		t.Fatalf("acquire past the cap succeeded (inUse=%d)", inUse)
	}
	if inUse != 3 {
		t.Fatalf("refused acquire reported inUse=%d, want 3", inUse)
	}
	if c.InUse("key-a") != 3 {
		t.Fatalf("InUse = %d, want 3", c.InUse("key-a"))
	}
	release() // the no-op returned by a refusal must be safe to call

	// Freeing one slot must let exactly one more in.
	releases[0]()
	if c.InUse("key-a") != 2 {
		t.Fatalf("InUse after release = %d, want 2", c.InUse("key-a"))
	}
	releaseNext, _, ok := c.TryAcquire("key-a")
	if !ok {
		t.Fatal("a freed slot was not reusable")
	}
	releases = append(releases[1:], releaseNext)
	if c.InUse("key-a") != 3 {
		t.Fatalf("InUse after reuse = %d, want 3", c.InUse("key-a"))
	}
	for _, r := range releases {
		r()
	}
	if c.InUse("key-a") != 0 {
		t.Fatalf("InUse at the end = %d, want 0", c.InUse("key-a"))
	}
}

// One caller's burst must not cost another caller anything.
func TestConcurrencyIsPerKey(t *testing.T) {
	c := NewConcurrency(1)

	releaseA, _, ok := c.TryAcquire("key-a")
	if !ok {
		t.Fatal("first caller was refused an idle cap")
	}
	if _, _, ok := c.TryAcquire("key-a"); ok {
		t.Fatal("the same caller got a second slot past a cap of 1")
	}
	// A different key is a different budget.
	releaseB, _, ok := c.TryAcquire("key-b")
	if !ok {
		t.Fatal("a second caller was refused because the first was busy")
	}
	if c.Active() != 2 {
		t.Fatalf("Active = %d, want 2 distinct callers", c.Active())
	}
	releaseA()
	releaseB()
}

// A double release must not hand out a free slot for ever.
func TestConcurrencyReleaseIsIdempotent(t *testing.T) {
	c := NewConcurrency(1)
	release, _, ok := c.TryAcquire("key-a")
	if !ok {
		t.Fatal("acquire refused")
	}
	release()
	release()
	release()
	if c.InUse("key-a") != 0 {
		t.Fatalf("InUse = %d after three releases, want 0", c.InUse("key-a"))
	}
	// Still exactly one slot: a broken release would have made this succeed twice.
	r1, _, ok := c.TryAcquire("key-a")
	if !ok {
		t.Fatal("the slot was lost by the extra releases")
	}
	if _, _, ok := c.TryAcquire("key-a"); ok {
		t.Fatal("a double release created an extra slot")
	}
	r1()
}

// The map must not keep a caller that stopped working.
func TestConcurrencyForgetsIdleCallers(t *testing.T) {
	c := NewConcurrency(2)
	for i := 0; i < 50; i++ {
		key := fmt.Sprintf("key-%d", i)
		release, _, ok := c.TryAcquire(key)
		if !ok {
			t.Fatalf("acquire for %s was refused", key)
		}
		release()
	}
	if c.Active() != 0 {
		t.Fatalf("Active = %d after 50 idle callers, want 0: the map is leaking keys", c.Active())
	}
}

// A disabled cap must behave like no cap at all, and still return a callable
// release so the caller keeps one code path.
func TestConcurrencyDisabled(t *testing.T) {
	for _, limit := range []int{0, -5} {
		c := NewConcurrency(limit)
		if c.Enabled() {
			t.Fatalf("limit %d reported Enabled", limit)
		}
		if c.Limit() != 0 {
			t.Fatalf("limit %d reported Limit %d", limit, c.Limit())
		}
		for i := 0; i < 100; i++ {
			release, inUse, ok := c.TryAcquire("key-a")
			if !ok {
				t.Fatalf("limit %d refused acquire %d", limit, i)
			}
			if inUse != 0 {
				t.Fatalf("limit %d counted inUse=%d while disabled", limit, inUse)
			}
			release()
		}
		if c.Active() != 0 {
			t.Fatalf("limit %d tracked %d callers while disabled", limit, c.Active())
		}
	}
}

// Nil receivers are reachable: the middleware asks a nil tracker whether it is
// enabled before doing anything else.
func TestConcurrencyNilReceiver(t *testing.T) {
	var c *Concurrency
	if c.Enabled() || c.Limit() != 0 || c.InUse("x") != 0 || c.Active() != 0 {
		t.Fatal("a nil tracker reported state")
	}
	release, inUse, ok := c.TryAcquire("x")
	if !ok || inUse != 0 {
		t.Fatalf("nil tracker refused an acquire: ok=%v inUse=%d", ok, inUse)
	}
	release()
}

// An empty key must not silently pool every anonymous caller into one bucket that
// a single request can exhaust.
func TestConcurrencyEmptyKeyIsNamed(t *testing.T) {
	c := NewConcurrency(1)
	if _, _, ok := c.TryAcquire(""); !ok {
		t.Fatal("empty key was refused an idle slot")
	}
	if c.InUse("anonymous") != 1 {
		t.Fatalf("empty key was not recorded under a name: Active=%d", c.Active())
	}
	if _, _, ok := c.TryAcquire("anonymous"); ok {
		t.Fatal("the named bucket did not hold the cap")
	}
}

// The real shape of the problem: many goroutines racing for a few slots. Exactly
// `limit` may hold a slot at any moment, and every acquired slot must come back.
func TestConcurrencyUnderContention(t *testing.T) {
	const (
		limit      = 4
		goroutines = 64
		perWorker  = 25
	)
	c := NewConcurrency(limit)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		held     int
		maxHeld  int
		acquired int
		refused  int
	)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				release, _, ok := c.TryAcquire("key-a")
				if !ok {
					mu.Lock()
					refused++
					mu.Unlock()
					continue
				}
				mu.Lock()
				held++
				acquired++
				if held > maxHeld {
					maxHeld = held
				}
				mu.Unlock()

				mu.Lock()
				held--
				mu.Unlock()
				release()
			}
		}()
	}
	wg.Wait()

	if maxHeld > limit {
		t.Fatalf("%d callers held a slot at once with a cap of %d", maxHeld, limit)
	}
	if acquired+refused != goroutines*perWorker {
		t.Fatalf("acquired %d + refused %d != %d attempts", acquired, refused, goroutines*perWorker)
	}
	if c.InUse("key-a") != 0 {
		t.Fatalf("InUse = %d after everyone finished, want 0", c.InUse("key-a"))
	}
	if c.Active() != 0 {
		t.Fatalf("Active = %d after everyone finished, want 0", c.Active())
	}
	// Refusals are reported, not asserted. Whether two goroutines actually overlap is
	// a property of the scheduler, not of the tracker: with a fast critical section a
	// run can pass every acquire. The invariants above (never more than `limit`
	// holders, nothing left behind, no lost attempts) hold either way.
	t.Logf("%d acquires, %d refusals, peak %d holders", acquired, refused, maxHeld)
}

// A release must be usable from a defer inside a goroutine that also returns early,
// which is how every handler will call it.
func TestConcurrencyDeferRelease(t *testing.T) {
	c := NewConcurrency(2)
	work := func(fail bool) {
		release, _, ok := c.TryAcquire("key-a")
		if !ok {
			t.Fatalf("acquire refused while idle")
		}
		defer release()
		if fail {
			return
		}
		if c.InUse("key-a") != 1 {
			t.Fatalf("InUse inside the work = %d, want 1", c.InUse("key-a"))
		}
	}
	work(true)
	work(false)
	if c.InUse("key-a") != 0 {
		t.Fatalf("InUse = %d, want 0: a deferred release did not run", c.InUse("key-a"))
	}
}

// The error text travels to a customer, so it has to name the operation and the
// remedy rather than leaking internals.
func TestConcurrencyKeysAreOpaque(t *testing.T) {
	// This test documents the contract the HTTP layer relies on: the tracker does
	// not parse the key, so the caller is free to pass a hash. Nothing here may
	// print or store the credential itself.
	c := NewConcurrency(1)
	token := "tvly-supersecret-value"
	release, _, ok := c.TryAcquire(Fingerprint(token))
	if !ok {
		t.Fatal("acquire refused")
	}
	defer release()
	if c.InUse(token) != 0 {
		t.Fatal("the tracker matched the raw token: it must be keyed by fingerprint")
	}
	if strings.Contains(fmt.Sprintf("%v", c.inUse), token) {
		t.Fatal("the tracker stored the raw token in its map")
	}
}
