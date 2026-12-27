package research

// Tests for the two refusals behind a 429.
//
// "research queue is full" used to cover both "you already have your own jobs running"
// and "the shared backlog is full". They need different remedies, so they get different
// types, messages and retry hints - and a caller that only knows the old umbrella error
// keeps working.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
)

func TestBusyErrorMatchesUmbrellaAndKind(t *testing.T) {
	key := &BusyError{Kind: BusyKeyLimit, InFlight: 2, Limit: 2}
	queue := &BusyError{Kind: BusyQueue, Depth: 16, QueueLimit: 16}

	// The umbrella stays true for both: existing callers only check "busy".
	for _, err := range []error{key, queue} {
		if !errors.Is(err, ErrBusy) {
			t.Fatalf("%T is not ErrBusy", err)
		}
	}

	if !errors.Is(key, ErrBusyKeyLimit) || errors.Is(key, ErrBusyQueue) {
		t.Fatal("the key-limit error does not match exactly its own sentinel")
	}
	if !errors.Is(queue, ErrBusyQueue) || errors.Is(queue, ErrBusyKeyLimit) {
		t.Fatal("the queue error does not match exactly its own sentinel")
	}

	// Nil-safe, because a decoded JSON error or a default value can reach here.
	var nilBusy *BusyError
	if !errors.Is(nilBusy, ErrBusy) {
		t.Fatal("nil BusyError should still be ErrBusy")
	}
	if nilBusy.Message() == "" || nilBusy.RetryAfter() <= 0 || nilBusy.Reason() == "" {
		t.Fatal("nil BusyError has no usable message, reason or retry hint")
	}
}

func TestBusyErrorMessagesDiffer(t *testing.T) {
	keyErr := &BusyError{Kind: BusyKeyLimit, InFlight: 2, Limit: 2}
	queueErr := &BusyError{Kind: BusyQueue, Depth: 16, QueueLimit: 16}
	key, queue := keyErr.Message(), queueErr.Message()

	if key == queue {
		t.Fatalf("both refusals read the same: %q", key)
	}
	// The numbers are the point: a customer should not need a log to know the limit.
	for _, want := range []string{"2", "RESEARCH_MAX_JOBS_PER_KEY"} {
		if !strings.Contains(key, want) {
			t.Fatalf("key-limit message %q does not mention %q", key, want)
		}
	}
	for _, want := range []string{"16", "backlog"} {
		if !strings.Contains(queue, want) {
			t.Fatalf("queue message %q does not mention %q", queue, want)
		}
	}
	if _, err := time.ParseDuration("1s"); err != nil {
		t.Fatal(err) // keeps the time import honest if the assertions change
	}
	if (&BusyError{Kind: BusyKeyLimit}).RetryAfter() <= (&BusyError{Kind: BusyQueue}).RetryAfter() {
		t.Fatal("a key limit should advertise a longer wait than a backlog that is draining")
	}
	if (&BusyError{Kind: BusyKeyLimit}).Reason() != "key_limit" {
		t.Fatal("key-limit reason label changed")
	}
	if (&BusyError{Kind: BusyQueue}).Reason() != "queue_full" {
		t.Fatal("queue reason label changed")
	}
}

func TestJobErrorTextIsSpecific(t *testing.T) {
	keyText := JobErrorText(&BusyError{Kind: BusyKeyLimit, InFlight: 1, Limit: 1})
	queueText := JobErrorText(&BusyError{Kind: BusyQueue, Depth: 3, QueueLimit: 3})
	if keyText == queueText {
		t.Fatalf("JobErrorText still collapses both refusals into %q", keyText)
	}
	// The umbrella without numbers still has to read sensibly.
	if got := JobErrorText(ErrBusy); strings.Contains(got, "queue") || got == "" {
		t.Fatalf("bare ErrBusy text = %q, want something neutral", got)
	}
	if got := JobErrorText(ErrUnavailable); got != "research storage unavailable" {
		t.Fatalf("unavailable text = %q", got)
	}
}

// The manager has to produce the typed errors itself, otherwise the API cannot tell
// which limit it is looking at.
//
// Needs a Redis: Create pings the store before it looks at the per-key budget, so the
// refusal only happens once storage is known to be reachable - which is the right order
// (a Redis outage is a 503, not a 429 telling the caller to slow down).
func TestCreateReportsKeyLimitWithNumbers(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TAVILYD_TEST_REDIS_URL"))
	if dsn == "" {
		t.Skip("TAVILYD_TEST_REDIS_URL is not set")
	}
	store, err := NewStore(dsn, time.Hour)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := &config.Config{ResearchQueue: 8, ResearchMaxJobsPerKey: 1}
	m := NewManager(cfg, nil, nil, store, nil)

	// One job already running for this key.
	job := &Job{ID: "a", Input: "q", Model: "mini", Key: "cust-1", Status: StatusPending}
	m.mu.Lock()
	m.jobs[job.ID] = job
	m.counts[job.Key] = 1
	m.mu.Unlock()

	_, _, createErr := m.Create(context.Background(), &Job{ID: "b", Input: "q", Model: "mini", Key: "cust-1"})
	var busy *BusyError
	if !errors.As(createErr, &busy) {
		t.Fatalf("Create with a full per-key budget = %v, want *BusyError", createErr)
	}
	if busy.Kind != BusyKeyLimit || busy.InFlight != 1 || busy.Limit != 1 {
		t.Fatalf("wrong numbers: %+v", busy)
	}
	if !errors.Is(createErr, ErrBusyKeyLimit) {
		t.Fatal("the error does not match ErrBusyKeyLimit")
	}
}

func TestQueuePushReportsBacklogWithNumbers(t *testing.T) {
	q := NewMemQueue(1)
	if err := q.Push(context.Background(), "first"); err != nil {
		t.Fatalf("first push: %v", err)
	}
	err := q.Push(context.Background(), "second")
	var busy *BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("push past the cap = %v, want *BusyError", err)
	}
	if busy.Kind != BusyQueue || busy.Depth != 1 || busy.QueueLimit != 1 {
		t.Fatalf("wrong numbers from the queue: %+v", busy)
	}
	if !errors.Is(err, ErrBusyQueue) {
		t.Fatal("the error does not match ErrBusyQueue")
	}
}
