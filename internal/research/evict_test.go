package research

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
)

// newEvictManager builds a Manager around a minimal config. store, llm and
// tools stay nil on purpose: sweep, Stats and Get-without-a-store never touch
// them, so a Redis client and an LLM http client would only add noise.
func newEvictManager(t *testing.T, ttl time.Duration, maxJobs int) *Manager {
	t.Helper()
	cfg := &config.Config{
		ResearchQueue:   4,
		ResearchWorkers: 1,
		ResearchJobTTL:  ttl,
		ResearchMaxJobs: maxJobs,
	}
	return NewManager(cfg, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// addJob inserts a job the way Create and run do, with an optional finish stamp.
// The status alone decides whether the sweep may consider it.
func addJob(t *testing.T, m *Manager, id, status string, finished time.Time) {
	t.Helper()
	m.jobs[id] = &Job{ID: id, Status: status}
	if !finished.IsZero() {
		m.finished[id] = finished
	}
}

func hasJob(m *Manager, id string) bool {
	_, ok := m.jobs[id]
	return ok
}

func TestSweepRemovesExpiredFinishedJobs(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	ttl := 30 * time.Minute
	m := newEvictManager(t, ttl, 0)
	addJob(t, m, "expired", StatusCompleted, now.Add(-31*time.Minute))
	addJob(t, m, "fresh", StatusFailed, now.Add(-29*time.Minute))
	if n := m.sweep(now); n != 1 {
		t.Fatalf("sweep removed %d jobs, want 1", n)
	}
	if hasJob(m, "expired") {
		t.Fatal("job past its TTL survived the sweep")
	}
	if !hasJob(m, "fresh") {
		t.Fatal("job inside its TTL was evicted early")
	}
	if _, ok := m.finished["expired"]; ok {
		t.Fatal("finish stamp outlived its job")
	}
	// The survivor is still just a cache entry: once its TTL passes, it goes too.
	if n := m.sweep(now.Add(2 * time.Minute)); n != 1 {
		t.Fatalf("second sweep removed %d jobs, want 1", n)
	}
	if jobs, _ := m.Stats(); jobs != 0 {
		t.Fatalf("jobs = %d after both sweeps, want 0", jobs)
	}
}

func TestSweepNeverRemovesRunningJob(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	// Both rules would fire for "live": a stale stamp and a map over the cap.
	m := newEvictManager(t, time.Minute, 1)
	m.jobs["live"] = &Job{ID: "live", Status: StatusCompleted}
	m.finished["live"] = now.Add(-time.Hour)
	m.active["live"] = &activeJob{}
	addJob(t, m, "done", StatusCompleted, now.Add(-time.Hour))

	if n := m.sweep(now); n != 1 {
		t.Fatalf("sweep removed %d jobs, want 1", n)
	}
	if !hasJob(m, "live") {
		t.Fatal("job still in m.active was evicted")
	}
	if hasJob(m, "done") {
		t.Fatal("expired finished job was kept")
	}
	if _, ok := m.finished["live"]; !ok {
		t.Fatal("finish stamp of the running job was dropped")
	}
}

func TestSweepNeverRemovesPendingOrInProgressJob(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	m := newEvictManager(t, time.Minute, 1)
	// Queued and running jobs are old and carry leftover stamps: neither fact
	// makes them evictable.
	m.jobs["queued"] = &Job{ID: "queued", Status: StatusPending, CreatedAt: now.Add(-3 * time.Hour)}
	m.finished["queued"] = now.Add(-3 * time.Hour)
	m.jobs["running"] = &Job{ID: "running", Status: StatusInProgress, CreatedAt: now.Add(-3 * time.Hour)}
	m.finished["running"] = now.Add(-3 * time.Hour)
	addJob(t, m, "done", StatusCompleted, now.Add(-3*time.Hour))

	if n := m.sweep(now); n != 1 {
		t.Fatalf("sweep removed %d jobs, want 1", n)
	}
	if !hasJob(m, "queued") || !hasJob(m, "running") {
		t.Fatalf("live work was evicted: jobs = %v", jobIDs(m))
	}
	if hasJob(m, "done") {
		t.Fatal("finished job was kept")
	}
}

func TestSweepCapKeepsNewestFinishedJobs(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	m := newEvictManager(t, 0, 3) // no time-based rule, cap of 3 only
	for i := 1; i <= 6; i++ {
		addJob(t, m, fmt.Sprintf("j%d", i), StatusCompleted, now.Add(time.Duration(i-6)*time.Minute))
	}
	if n := m.sweep(now); n != 3 {
		t.Fatalf("sweep removed %d jobs, want 3", n)
	}
	for _, id := range []string{"j1", "j2", "j3"} {
		if hasJob(m, id) {
			t.Errorf("%s is among the three oldest and should be gone", id)
		}
	}
	for _, id := range []string{"j4", "j5", "j6"} {
		if !hasJob(m, id) {
			t.Errorf("%s is among the three newest and should be kept", id)
		}
	}
	if jobs, _ := m.Stats(); jobs != 3 {
		t.Fatalf("jobs = %d after the cap sweep, want 3", jobs)
	}
}

func TestSweepCapNeverRemovesRunningJob(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	m := newEvictManager(t, 0, 2)
	m.jobs["live"] = &Job{ID: "live", Status: StatusInProgress}
	m.active["live"] = &activeJob{}
	// Oldest stamp in the map: if m.active were ignored, the cap would take it.
	m.finished["live"] = now.Add(-10 * time.Hour)
	for i := 1; i <= 3; i++ {
		addJob(t, m, fmt.Sprintf("j%d", i), StatusCompleted, now.Add(time.Duration(i)*time.Minute))
	}

	if n := m.sweep(now); n != 2 {
		t.Fatalf("sweep removed %d jobs, want 2", n)
	}
	if !hasJob(m, "live") {
		t.Fatal("the cap evicted a running job")
	}
	if hasJob(m, "j1") || hasJob(m, "j2") {
		t.Fatalf("cap did not take the oldest finished jobs: jobs = %v", jobIDs(m))
	}
	if !hasJob(m, "j3") {
		t.Fatal("cap removed a job it did not need to")
	}
}

func TestStatsReportsPostSweepSize(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	m := newEvictManager(t, 10*time.Minute, 0)
	addJob(t, m, "old1", StatusCompleted, now.Add(-11*time.Minute))
	addJob(t, m, "old2", StatusFailed, now.Add(-30*time.Minute))
	addJob(t, m, "new1", StatusCompleted, now.Add(-9*time.Minute))
	m.jobs["queued"] = &Job{ID: "queued", Status: StatusPending}
	m.jobs["live"] = &Job{ID: "live", Status: StatusInProgress}
	m.active["live"] = &activeJob{}

	if jobs, inFlight := m.Stats(); jobs != 5 || inFlight != 1 {
		t.Fatalf("before sweep: jobs = %d, inFlight = %d, want 5 and 1", jobs, inFlight)
	}
	if n := m.sweep(now); n != 2 {
		t.Fatalf("sweep removed %d jobs, want 2", n)
	}
	if jobs, inFlight := m.Stats(); jobs != 3 || inFlight != 1 {
		t.Fatalf("after sweep: jobs = %d, inFlight = %d, want 3 and 1", jobs, inFlight)
	}
}

func TestGetAfterEvictionWithoutStore(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	// No store, so an evicted job has nowhere to fall back to: this pins the
	// boundary. With a real store the same call returns the Redis copy until
	// RESEARCH_RESULT_TTL expires it, which is why eviction is a heap-only
	// decision.
	m := newEvictManager(t, time.Minute, 0)
	addJob(t, m, "job", StatusCompleted, now.Add(-2*time.Minute))
	if !hasJob(m, "job") {
		t.Fatal("job missing before the sweep")
	}
	m.sweep(now)
	if hasJob(m, "job") {
		t.Fatal("expired job survived the sweep")
	}
	if _, err := m.Get(context.Background(), "job"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after eviction = %v, want ErrNotFound", err)
	}
}

func TestSweeperStopsOnClose(t *testing.T) {
	m := newEvictManager(t, time.Minute, 0)
	m.Start(context.Background())
	// Close cancels the root context; the sweeper observed it and returned, or
	// this wait would hit the timeout instead of hanging the whole binary.
	done := make(chan struct{})
	go func() {
		m.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not stop the sweeper goroutine")
	}
}

func TestCloseWithoutStartDoesNotPanic(t *testing.T) {
	// No Start call: no root context, no workers, no sweeper, and m.cancel is
	// nil. Close has to stay safe for a manager that never started.
	m := newEvictManager(t, time.Minute, 1)
	m.Close()
	m.Close()
	if jobs, inFlight := m.Stats(); jobs != 0 || inFlight != 0 {
		t.Fatalf("Stats = %d, %d on an idle manager", jobs, inFlight)
	}
}

func TestSweeperInterval(t *testing.T) {
	cases := []struct {
		name    string
		ttl     time.Duration
		maxJobs int
		want    time.Duration
	}{
		{"ttl/4", time.Minute, 0, 15 * time.Second},
		{"two minutes", 2 * time.Minute, 0, 30 * time.Second},
		{"lands on the ceiling", 4 * time.Minute, 0, time.Minute},
		{"long ttl clamps", 24 * time.Hour, 0, time.Minute},
		{"under the floor clamps", 0, 100, 10 * time.Second},
		{"fully disabled", 0, 0, 30 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newEvictManager(t, tc.ttl, tc.maxJobs)
			if got := m.sweepInterval(); got != tc.want {
				t.Fatalf("sweepInterval = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRecordFinishOnlyForTerminalJobs(t *testing.T) {
	m := newEvictManager(t, time.Minute, 0)
	m.recordFinishLocked(&Job{ID: "queued", Status: StatusPending})
	m.recordFinishLocked(&Job{ID: "running", Status: StatusInProgress})
	if _, ok := m.finished["queued"]; ok {
		t.Fatal("pending job got a finish stamp")
	}
	if _, ok := m.finished["running"]; ok {
		t.Fatal("in-progress job got a finish stamp")
	}
	m.recordFinishLocked(&Job{ID: "ok", Status: StatusCompleted})
	m.recordFinishLocked(&Job{ID: "bad", Status: StatusFailed})
	if len(m.finished) != 2 {
		t.Fatalf("finished stamps = %v, want only the terminal jobs", m.finished)
	}
	m.recordFinishLocked(nil) // must not panic on a missing job
}

func TestSweepGuardsIncompleteManager(t *testing.T) {
	now := time.Now()
	var nilMgr *Manager
	if n := nilMgr.sweep(now); n != 0 {
		t.Fatalf("nil manager swept %d jobs", n)
	}
	if jobs, inFlight := nilMgr.Stats(); jobs != 0 || inFlight != 0 {
		t.Fatalf("nil manager stats = %d, %d", jobs, inFlight)
	}
	// A zero Manager has no config, so no rule can be evaluated.
	bare := &Manager{}
	if n := bare.sweep(now); n != 0 {
		t.Fatalf("config-less manager swept %d jobs", n)
	}
	if got := bare.sweepInterval(); got != sweepIdle {
		t.Fatalf("config-less sweepInterval = %v, want %v", got, sweepIdle)
	}
}

// TestEvictionConfigWiring pins both knobs at the loader, not just at the struct:
// STATE.md records a case where a setting existed as a field but the loader never
// read it. This lives here because the two env vars only exist for the sweep.
func TestEvictionConfigWiring(t *testing.T) {
	cfg, err := config.LoadFrom(func(string) string { return "" })
	if err != nil {
		t.Fatalf("LoadFrom(defaults) = %v", err)
	}
	if cfg.ResearchJobTTL != 30*time.Minute || cfg.ResearchMaxJobs != 500 {
		t.Fatalf("eviction defaults = %v/%d, want 30m/500", cfg.ResearchJobTTL, cfg.ResearchMaxJobs)
	}
	env := map[string]string{"RESEARCH_JOB_TTL": "2m", "RESEARCH_MAX_JOBS": "7"}
	cfg, err = config.LoadFrom(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadFrom(overrides) = %v", err)
	}
	if cfg.ResearchJobTTL != 2*time.Minute || cfg.ResearchMaxJobs != 7 {
		t.Fatalf("eviction overrides = %v/%d, want 2m/7", cfg.ResearchJobTTL, cfg.ResearchMaxJobs)
	}
	// 0/0 is the documented off switch for both rules and must stay loadable.
	off := map[string]string{"RESEARCH_JOB_TTL": "0", "RESEARCH_MAX_JOBS": "0"}
	if _, err := config.LoadFrom(func(k string) string { return off[k] }); err != nil {
		t.Fatalf("LoadFrom(disabled) = %v, want 0/0 to be accepted", err)
	}
}

// jobIDs lists the in-memory ids in sorted order so a failure message does not
// depend on map iteration.
func jobIDs(m *Manager) []string {
	ids := make([]string, 0, len(m.jobs))
	for id := range m.jobs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
