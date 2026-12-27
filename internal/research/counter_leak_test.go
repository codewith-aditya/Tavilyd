package research

// Regression tests for the per-key counter leak.
//
// The symptom was a permanent 429 "research queue is full" after MAX_JOBS_PER_KEY
// requests: Create took a slot, and nothing ever gave it back. Three separate paths
// could drop it, so each one has a test:
//
//  1. the worker counted the job a second time, on a key that arrived empty (fixed by
//     persisting the key and by not counting on load);
//  2. cancelling a queued job removed the id but kept the slot;
//  3. the store round-trip itself, which is what made the key empty in the first place.
//
// The first test needs a real Redis because it goes through Create; the rest are pure.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
)

// testManager builds a manager with the in-process queue, which is enough for every
// path except the store round-trip.
func testManager(t *testing.T, store *Store, maxPerKey int) *Manager {
	t.Helper()
	cfg := &config.Config{
		ResearchQueue:           8,
		ResearchMaxJobsPerKey:   maxPerKey,
		ResearchJobTTL:          time.Minute,
		ResearchMaxJobs:         100,
		ResearchDeadlineMini:    30 * time.Second,
		ResearchDeadlinePro:     30 * time.Second,
		ResearchMaxLLMCallsMini: 1,
	}
	return NewManager(cfg, nil, nil, store, nil)
}

// countFor reads one key's slot count under the manager lock.
func countFor(m *Manager, key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counts[key]
}

// TestLoadQueuedDoesNotTakeASecondSlot is the exact bug: a job created once must count
// once, however many times a worker picks it up.
func TestLoadQueuedDoesNotTakeASecondSlot(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TAVILYD_TEST_REDIS_URL"))
	if dsn == "" {
		t.Skip("TAVILYD_TEST_REDIS_URL is not set")
	}
	store, err := NewStore(dsn, time.Hour)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	m := testManager(t, store, 1)
	ctx := context.Background()
	job := &Job{ID: "leak-" + time.Now().Format("150405.000000000"), Input: "q", Model: "mini", Key: "cust-leak"}

	if _, unsub, err := m.Create(ctx, job); err != nil {
		t.Fatalf("Create: %v", err)
	} else if unsub != nil {
		defer unsub()
	}
	if got := countFor(m, job.Key); got != 1 {
		t.Fatalf("after Create the key holds %d slots, want 1", got)
	}

	// The store has to give the key back, or the worker cannot know whose slot it is.
	stored, err := store.Get(ctx, job.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if stored.Key != job.Key {
		t.Fatalf("stored job key = %q, want %q: the reloaded job cannot release the right slot", stored.Key, job.Key)
	}

	// Emulate the worker: take the id off the queue, load the job, and check the count.
	q, ok := m.queue.(*memQueue)
	if !ok {
		t.Fatalf("expected the in-process queue, got %T", m.queue)
	}
	var id string
	select {
	case id = <-q.ch:
	default:
		t.Fatal("nothing was queued by Create")
	}
	if _, err := m.loadQueued(ctx, id); err != nil {
		t.Fatalf("loadQueued: %v", err)
	}
	if got := countFor(m, job.Key); got != 1 {
		t.Fatalf("after a worker load the key holds %d slots, want 1: the job was counted twice", got)
	}

	// The cap still applies - that part was always correct.
	if _, _, err := m.Create(ctx, &Job{ID: job.ID + "-second", Input: "q", Model: "mini", Key: job.Key}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Create with a cap of 1 = %v, want ErrBusy", err)
	}

	// Finishing the job hands the slot back, and the key can create again. This is the
	// assertion that fails on the leaking code, because the slot never came back.
	m.mu.Lock()
	if m.counts[job.Key] > 0 {
		m.counts[job.Key]--
	}
	m.mu.Unlock()
	if _, unsub, err := m.Create(ctx, &Job{ID: job.ID + "-third", Input: "q", Model: "mini", Key: job.Key}); err != nil {
		t.Fatalf("Create after the job finished: %v", err)
	} else if unsub != nil {
		unsub()
	}
}

// TestCancelQueuedReleasesSlot covers the second leak: the SSE disconnect path cancels
// a pending job, and the slot has to come back without a worker ever running it.
func TestCancelQueuedReleasesSlot(t *testing.T) {
	m := testManager(t, nil, 2)
	job := &Job{ID: "pending-1", Input: "q", Model: "mini", Key: "cust-cancel", Status: StatusPending}

	m.mu.Lock()
	m.jobs[job.ID] = job
	m.counts[job.Key] = 1 // what Create would have taken
	m.mu.Unlock()

	m.Cancel(job.ID)

	if got := countFor(m, job.Key); got != 0 {
		t.Fatalf("after cancelling a queued job the key holds %d slots, want 0", got)
	}
	m.mu.Lock()
	_, stillThere := m.jobs[job.ID]
	m.mu.Unlock()
	if stillThere {
		t.Fatal("cancelled job is still in the live map")
	}
}

// A running job must not be released twice: run() already owns that decrement, and
// double-releasing would let the key run one extra job for free.
func TestCancelRunningJobLeavesTheSlotToRun(t *testing.T) {
	m := testManager(t, nil, 2)
	cancelled := false
	job := &Job{ID: "running-1", Input: "q", Model: "mini", Key: "cust-run", Status: StatusInProgress}

	m.mu.Lock()
	m.jobs[job.ID] = job
	m.active[job.ID] = &activeJob{cancel: func() { cancelled = true }}
	m.counts[job.Key] = 1
	m.mu.Unlock()

	m.Cancel(job.ID)

	if !cancelled {
		t.Fatal("Cancel did not cancel the running job")
	}
	if got := countFor(m, job.Key); got != 1 {
		t.Fatalf("cancelling a running job changed the count to %d, want it left at 1 for run()", got)
	}
}

// Cancel on an id nobody knows must be a no-op, not a panic or a negative count.
func TestCancelUnknownJobIsSafe(t *testing.T) {
	m := testManager(t, nil, 2)
	m.Cancel("does-not-exist")
	if got := countFor(m, ""); got != 0 {
		t.Fatalf("counts grew for an unknown id: %d", got)
	}
}
