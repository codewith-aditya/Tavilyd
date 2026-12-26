package research

// The read side of the job lock.
//
// One object (`*Job`) is written by the worker that owns it and read by three other
// places: `GET /research/{id}` (through Get), the SSE handler (through publish) and
// the eviction sweeper. The write path goes through `Manager.mu`; these tests pin the
// read path - a snapshot taken under the lock must be complete, deep, and stable
// after the lock is released. Run under `-race` they also cover the ordering.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
)

// liveManager builds the smallest Manager that can hold a job without a store or a
// worker pool: the job map, its side maps, and the config the sweeper reads.
func liveManager(t *testing.T) *Manager {
	t.Helper()
	return &Manager{
		cfg:      &config.Config{},
		jobs:     make(map[string]*Job),
		finished: make(map[string]time.Time),
		active:   make(map[string]*activeJob),
		subs:     make(map[string]map[chan Event]struct{}),
		counts:   make(map[string]int),
	}
}

func TestJobCloneIsIndependent(t *testing.T) {
	favicon := "https://example.test/favicon.ico"
	job := &Job{
		ID:          "job-1",
		Input:       "question",
		Content:     "report",
		Sources:     []Source{{ID: 1, Title: "a", URL: "https://a.test", Favicon: &favicon}},
		ContentJSON: []byte(`{"k":"v"}`),
		Files:       []File{{Name: "notes.txt", Content: "hello"}},
	}

	cp := job.Clone()
	if cp == job {
		t.Fatal("Clone returned the same pointer")
	}

	// The engine rewrites these in place, so a shallow copy would hand the reader
	// memory that is still being written.
	job.Sources[0].Title = "changed"
	job.ContentJSON[0] = 'X'
	job.Files[0].Content = "changed"
	job.Content = "changed"

	if cp.Sources[0].Title != "a" {
		t.Fatalf("clone shares the sources slice: %q", cp.Sources[0].Title)
	}
	if string(cp.ContentJSON) != `{"k":"v"}` {
		t.Fatalf("clone shares the raw JSON buffer: %s", cp.ContentJSON)
	}
	if cp.Files[0].Content != "hello" {
		t.Fatalf("clone shares the files slice: %q", cp.Files[0].Content)
	}
	if cp.Content != "report" {
		t.Fatalf("clone shares the content string: %q", cp.Content)
	}

	// Nil-safe: sweeper and Get both call it on whatever the map holds.
	var nilJob *Job
	if got := nilJob.Clone(); got != nil {
		t.Fatalf("Clone of nil = %+v, want nil", got)
	}
}

func TestGetReturnsSnapshot(t *testing.T) {
	m := liveManager(t)
	ctx := context.Background()
	job := &Job{ID: "job-2", Status: StatusInProgress, Content: "partial"}
	m.jobs[job.ID] = job

	got, err := m.Get(ctx, job.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Content != "partial" {
		t.Fatalf("Get returned %q", got.Content)
	}

	// The worker keeps writing after the read; the copy the caller holds must not
	// change under it.
	m.mu.Lock()
	job.Content = "finished"
	job.Status = StatusCompleted
	m.mu.Unlock()

	if got.Content != "partial" || got.Status != StatusInProgress {
		t.Fatalf("the snapshot followed later writes: %q / %q", got.Content, got.Status)
	}
}

// A manager without a store is a test or one-shot tool, but the live map still has
// to answer: the in-memory copy is the freshest view of a running job.
func TestGetServesLiveJobWithoutStore(t *testing.T) {
	m := liveManager(t)
	m.jobs["job-3"] = &Job{ID: "job-3", Status: StatusInProgress}

	got, err := m.Get(context.Background(), "job-3")
	if err != nil || got == nil || got.ID != "job-3" {
		t.Fatalf("Get without a store = %+v, %v; want the live job", got, err)
	}
	if _, err := m.Get(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown id = %v, want ErrNotFound", err)
	}
}

// TestConcurrentGetWhileJobIsWritten hammers the read path while a writer applies the
// same kind of mutation the engine does. It asserts consistency, and under `-race`
// it is the test that would have caught the old copy-outside-the-lock.
func TestConcurrentGetWhileJobIsWritten(t *testing.T) {
	m := liveManager(t)
	ctx := context.Background()
	job := &Job{ID: "job-4", Status: StatusInProgress, Content: ""}
	m.jobs[job.ID] = job

	// The writer uses the same contract as Manager.run: mutate under m.mu.
	apply := func(fn func(*Job)) {
		m.mu.Lock()
		fn(job)
		m.mu.Unlock()
	}

	const iterations = 300
	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(stop)
		for i := 1; i <= iterations; i++ {
			apply(func(j *Job) {
				j.Round = i
				j.LLMCalls = i
				j.Content = "x"
				j.Sources = []Source{{ID: i, Title: "t"}}
			})
			// Yield so the reader interleaves rather than running after the writer.
			time.Sleep(time.Microsecond)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			snap, err := m.Get(ctx, job.ID)
			if err != nil || snap == nil {
				t.Errorf("Get during writes = %+v, %v", snap, err)
				return
			}
			// Fields written together must be observed together: a torn copy would
			// show a round number that does not match the call count.
			if snap.Round != snap.LLMCalls {
				t.Errorf("torn snapshot: round=%d llm_calls=%d", snap.Round, snap.LLMCalls)
				return
			}
			if snap.Round > 0 && len(snap.Sources) != 1 {
				t.Errorf("torn sources in snapshot at round %d: %+v", snap.Round, snap.Sources)
				return
			}
		}
	}()

	wg.Wait()
	if job.Round != iterations {
		t.Fatalf("writer stopped early: round=%d", job.Round)
	}
}
