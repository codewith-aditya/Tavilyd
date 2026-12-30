package research

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/llm"
)

// Manager owns the worker pool, the in-memory live view and SSE subscribers.
type Manager struct {
	cfg     *config.Config
	llm     *llm.Client
	tools   Tools
	browser Browser
	stats   BrowseStats
	store   *Store
	log     *slog.Logger

	// queue is the backlog. In production it is Redis (ReplicaQueue), so ids
	// survive a restart and a sibling can take them over; the in-process version is
	// what a manager built without one gets, which keeps tests dependency-free.
	queue  Queue
	mu     sync.Mutex
	active map[string]*activeJob
	jobs   map[string]*Job
	// finished holds the moment each job reached a terminal status. It lives
	// here rather than on Job so the JSON body of GET /research/{id} keeps the
	// shape its OpenAPI contract test pins.
	finished map[string]time.Time
	subs     map[string]map[chan Event]struct{}
	counts   map[string]int
	wg       sync.WaitGroup
	root     context.Context
	cancel   context.CancelFunc
}

type activeJob struct {
	cancel context.CancelFunc
}

// NewManager builds the manager; call Start to launch workers.
func NewManager(cfg *config.Config, client *llm.Client, tools Tools, store *Store, log *slog.Logger) *Manager {
	return &Manager{
		cfg: cfg, llm: client, tools: tools, store: store, log: log,
		queue:    NewMemQueue(cfg.ResearchQueue),
		active:   make(map[string]*activeJob),
		jobs:     make(map[string]*Job),
		finished: make(map[string]time.Time),
		subs:     make(map[string]map[chan Event]struct{}),
		counts:   make(map[string]int),
	}
}

// UseQueue replaces the in-process backlog with a shared one. It must be called
// before Start: the worker loop captures the queue when it launches, and swapping it
// under a running pool would strand whatever the old one still holds.
func (m *Manager) UseQueue(q Queue) {
	if q == nil {
		return
	}
	m.queue = q
}

// UseBrowser attaches the browsing runtime every job may drive when its request
// asked for it. It must be called before Start, and a nil browser is the normal
// "BROWSE_ENABLED is off or BROWSER_URL is unusable" case: jobs that ask to browse
// then run the search-only loop and record why.
//
// stats is optional and receives the two process-wide counters.
func (m *Manager) UseBrowser(browser Browser, stats BrowseStats) {
	m.browser = browser
	m.stats = stats
}

// Start launches the worker pool, the job sweeper and - when the backlog is shared -
// the liveness heartbeat and the reclaim supervisor.
func (m *Manager) Start(parent context.Context) {
	m.root, m.cancel = context.WithCancel(parent)
	for i := 0; i < m.cfg.ResearchWorkers; i++ {
		m.wg.Add(1)
		go m.worker(i)
	}
	m.wg.Add(1)
	go m.sweeper()
	if q, ok := m.queue.(*ReplicaQueue); ok {
		m.wg.Add(1)
		go m.heartbeat(q)
		m.wg.Add(1)
		go m.reclaimer(q)
	}
}

// Close stops the worker pool, the sweeper and the queue supervisors.
//
// A shared backlog is left in place on purpose: the ids belong to this replica's
// list, and a restart with the same REPLICA_ID drains them immediately. The liveness
// key is deleted first, so a sibling reclaims the list right away instead of waiting
// out the TTL.
func (m *Manager) Close() {
	if m.cancel != nil {
		m.cancel()
	}
	m.wg.Wait()
	if q, ok := m.queue.(*ReplicaQueue); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = q.Dead(ctx)
		cancel()
		_ = q.Close()
	}
}

// Create registers a job and subscribes to its events (stream mode).
func (m *Manager) Create(ctx context.Context, job *Job) (<-chan Event, func(), error) {
	if err := m.store.Ping(ctx); err != nil {
		return nil, nil, ErrUnavailable
	}
	m.mu.Lock()
	if inFlight := m.counts[job.Key]; inFlight >= m.cfg.ResearchMaxJobsPerKey {
		limit := m.cfg.ResearchMaxJobsPerKey
		m.mu.Unlock()
		return nil, nil, &BusyError{Kind: BusyKeyLimit, InFlight: inFlight, Limit: limit}
	}
	m.counts[job.Key]++
	job.Status = StatusPending
	job.CreatedAt = time.Now().UTC()
	// Save marshals every field of the job, so it gets a snapshot taken here, under
	// the lock: a worker may already be writing its own copy otherwise.
	if err := m.store.Save(ctx, job.Clone()); err != nil {
		m.counts[job.Key]--
		m.mu.Unlock()
		return nil, nil, ErrUnavailable
	}
	m.jobs[job.ID] = job
	ch := make(chan Event, 32)
	if m.subs[job.ID] == nil {
		m.subs[job.ID] = make(map[chan Event]struct{})
	}
	m.subs[job.ID][ch] = struct{}{}
	m.mu.Unlock()

	unsub := func() {
		m.mu.Lock()
		if subs, ok := m.subs[job.ID]; ok {
			delete(subs, ch)
			if len(subs) == 0 {
				delete(m.subs, job.ID)
			}
		}
		m.mu.Unlock()
	}

	// The id goes to the backlog after the job is stored: a worker that pops it
	// reads the job back from the store, so the store write has to be visible first.
	if err := m.queue.Push(ctx, job.ID); err != nil {
		unsub()
		m.mu.Lock()
		m.counts[job.Key]--
		delete(m.jobs, job.ID)
		m.mu.Unlock()
		// The queue already returns a typed BusyError with its depth; passing it
		// through keeps "backlog full" distinguishable from "your key is limited".
		var busy *BusyError
		if errors.As(err, &busy) {
			return nil, nil, busy
		}
		if errors.Is(err, ErrBusy) {
			return nil, nil, &BusyError{Kind: BusyQueue}
		}
		return nil, nil, ErrUnavailable
	}
	return ch, unsub, nil
}

// Cancel aborts a job: a running one is cancelled, a queued one is removed from the
// backlog. Cancelling a job that another replica owns is out of scope - the id is not
// in this replica's list, and reaching into a sibling's list would need a lock the
// queue does not have.
//
// A cancelled queued job also gives its per-key slot back. Without that, the SSE
// disconnect path (which cancels whatever it was waiting for) leaked a slot per
// disconnect, and enough of them exhausted the key permanently - the same symptom as
// the double-count bug, from a different direction. A running job is left alone: run()
// owns that decrement.
func (m *Manager) Cancel(id string) {
	m.mu.Lock()
	aj := m.active[id]
	job, queued := m.jobs[id]
	// Only a job that never started holds a slot that nothing else will release.
	pending := queued && job != nil && job.Status == StatusPending
	m.mu.Unlock()

	if aj != nil && aj.cancel != nil {
		aj.cancel()
		return
	}
	if pending {
		m.mu.Lock()
		if m.counts[job.Key] > 0 {
			m.counts[job.Key]--
		}
		delete(m.jobs, id)
		m.mu.Unlock()
	}
	if m.queue != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = m.queue.Remove(ctx, id)
		cancel()
	}
}

// Get returns the live job if present, else the stored one. An evicted job is
// not gone for callers: it is still served from the store until its result TTL
// expires, which is why eviction changes nothing here.
//
// The copy happens while the lock is held, and it is a deep copy (Clone): the job in
// the map keeps being rewritten by the worker that owns it, so returning a copy made
// outside the lock - or a shallow one sharing the sources slice - hands the caller
// memory that another goroutine is still writing.
func (m *Manager) Get(ctx context.Context, id string) (*Job, error) {
	if m == nil {
		return nil, ErrNotFound
	}
	m.mu.Lock()
	snapshot := m.jobs[id].Clone()
	m.mu.Unlock()
	if snapshot != nil {
		return snapshot, nil
	}
	// The live map is consulted first and the store second: an in-memory job is the
	// freshest answer, and a manager without a store (tests, one-shot tools) can
	// still serve it.
	if m.store == nil {
		return nil, ErrNotFound
	}
	return m.store.Get(ctx, id)
}

// worker drains the backlog one id at a time.
//
// The queue carries ids, not jobs: that is what makes it durable across a restart and
// shareable between replicas. The job itself comes back from the store, which also
// tells the worker whether the job still needs running - a reclaimed id can belong to
// a job that finished before its owner died.
func (m *Manager) worker(n int) {
	defer m.wg.Done()
	_ = n // retained in the signature: the id shows up in goroutine dumps
	for {
		select {
		case <-m.root.Done():
			return
		default:
		}
		id, err := m.queue.Pop(m.root, popBlockDuration)
		if err != nil {
			if m.root.Err() != nil {
				return
			}
			if m.log != nil {
				m.log.Warn("research queue unavailable, retrying", "error", err)
			}
			// Back off rather than spin on a Redis that is refusing connections.
			select {
			case <-m.root.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		if id == "" {
			continue // nothing waiting; Pop already spent the block window
		}
		job, jerr := m.loadQueued(m.root, id)
		if jerr != nil {
			if m.log != nil && m.root.Err() == nil {
				m.log.Warn("research job could not be loaded from the store", "job", id, "error", jerr)
			}
			continue
		}
		if job == nil {
			// Terminal or expired: retire the id so it cannot be reclaimed for ever.
			_ = m.queue.Ack(m.root, id)
			continue
		}
		m.run(job)
		_ = m.queue.Ack(m.root, id)
	}
}

// loadQueued reads a job back from the store, registering it in the live view.
//
// A nil job with a nil error means "nothing to do": the record expired, or it is
// already finished and this id is a leftover from a reclaim.
func (m *Manager) loadQueued(ctx context.Context, id string) (*Job, error) {
	if m.store == nil {
		return nil, ErrNotFound
	}
	job, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, nil
	}
	if terminal(job.Status) {
		return nil, nil
	}
	m.mu.Lock()
	if _, running := m.active[id]; running {
		m.mu.Unlock()
		return nil, nil
	}
	m.jobs[id] = job
	// Deliberately not counting here. Create already took the per-key slot for this
	// job, and a reclaimed job's slot belongs to the replica that accepted it - adding
	// one here charged every job twice and, when the stored copy carried no key, charged
	// the empty key while the real one was never released. That combination turned the
	// per-key cap into a permanent 429 after MAX_JOBS_PER_KEY requests.
	m.mu.Unlock()
	return job, nil
}

// heartbeat keeps this replica's liveness key fresh while the process is up.
func (m *Manager) heartbeat(q *ReplicaQueue) {
	defer m.wg.Done()
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	// The first beat is immediate: a replica that just started must not look dead to
	// a sibling that happens to reclaim at the same moment.
	_ = q.Heartbeat(m.root)
	for {
		select {
		case <-m.root.Done():
			return
		case <-t.C:
			if err := q.Heartbeat(m.root); err != nil && m.log != nil {
				m.log.Warn("research queue heartbeat failed", "error", err)
			}
		}
	}
}

// reclaimer adopts the backlog of replicas whose liveness key expired.
func (m *Manager) reclaimer(q *ReplicaQueue) {
	defer m.wg.Done()
	t := time.NewTicker(reclaimEvery)
	defer t.Stop()
	for {
		select {
		case <-m.root.Done():
			return
		case <-t.C:
			if _, err := q.Reclaim(m.root); err != nil && m.log != nil && m.root.Err() == nil {
				m.log.Warn("research queue reclaim failed", "error", err)
			}
		}
	}
}

func (m *Manager) run(job *Job) {
	tier := MiniTier()
	deadline := m.cfg.ResearchDeadlineMini
	if job.Model == "pro" {
		tier = ProTier()
		deadline = m.cfg.ResearchDeadlinePro
	}
	tier.Deadline = deadline
	tier.Synthesis = m.cfg.ResearchSynthesisTimeout
	tier.MaxLLM = m.cfg.ResearchMaxLLMCallsMini
	tier.MaxTokens = m.cfg.ResearchMaxTokensMini
	tier.Pages = m.cfg.ResearchMaxPagesMini
	if job.Model == "pro" {
		tier.MaxLLM = m.cfg.ResearchMaxLLMCallsPro
		tier.MaxTokens = m.cfg.ResearchMaxTokensPro
		tier.Pages = m.cfg.ResearchMaxPagesPro
	}

	// A manager that was never Start()ed has no root context; a background one keeps
	// the worker from panicking on a nil context instead of failing the job.
	root := m.root
	if root == nil {
		root = context.Background()
	}
	ctx, cancel := context.WithTimeout(root, deadline)
	defer cancel()

	// The job handed to the engine is the same object readers copy, so every field
	// the worker sets is set under m.mu, and every copy handed out is a Clone. The
	// engine routes its own writes through this writer for the same reason.
	apply := func(fn func(*Job)) {
		m.mu.Lock()
		fn(job)
		m.mu.Unlock()
	}

	m.mu.Lock()
	m.active[job.ID] = &activeJob{cancel: cancel}
	job.Status = StatusInProgress
	startSnapshot := job.Clone()
	m.mu.Unlock()
	_ = m.store.Save(context.Background(), startSnapshot)
	m.publish(job.ID, Event{Type: "progress", Stage: "planning", Detail: "job started"})

	engine := NewEngine(m.llm, m.tools, tier, m.log, m.browser)
	engine.SetBrowseStats(m.stats)
	start := time.Now()
	err := engine.RunWith(ctx, job, apply, func(ev Event) { m.publish(job.ID, ev) })
	elapsed := time.Since(start).Seconds()

	m.mu.Lock()
	job.ResponseTime = elapsed
	if err != nil {
		job.Status = StatusFailed
		job.Error = err.Error()
	} else {
		job.Status = StatusCompleted
	}
	delete(m.active, job.ID)
	m.recordFinishLocked(job)
	if m.counts[job.Key] > 0 {
		m.counts[job.Key]--
	}
	// One snapshot serves both the store write and the event stream: the job must
	// not be read field by field after the lock is released.
	done := job.Clone()
	m.mu.Unlock()

	_ = m.store.Save(context.Background(), done)

	if err != nil {
		m.publish(job.ID, Event{Type: "error", Error: done.Error})
		return
	}
	events := done.Content
	// Send the report in chunks so clients can render progressively.
	for len(events) > 0 {
		n := 400
		if len(events) < n {
			n = len(events)
		}
		m.publish(job.ID, Event{Type: "delta", Delta: events[:n]})
		events = events[n:]
	}
	m.publish(job.ID, Event{Type: "done", Sources: done.Sources, ResponseTime: done.ResponseTime})
}

func (m *Manager) publish(id string, ev Event) {
	m.mu.Lock()
	subs := m.subs[id]
	channels := make([]chan Event, 0, len(subs))
	for ch := range subs {
		channels = append(channels, ch)
	}
	m.mu.Unlock()
	for _, ch := range channels {
		select {
		case ch <- ev:
		default: // slow subscriber: drop rather than block the job
		}
	}
}

// Health reports Redis availability for /research.
func (m *Manager) Health(ctx context.Context) error {
	return m.store.Ping(ctx)
}

// JobErrorText is used by the API for a friendly failure message.
func JobErrorText(err error) string {
	switch {
	case errors.Is(err, ErrUnavailable):
		return "research storage unavailable"
	case errors.Is(err, ErrBusy):
		var busy *BusyError
		if errors.As(err, &busy) {
			return busy.Message()
		}
		return "research is busy; retry shortly"
	default:
		return fmt.Sprintf("%v", err)
	}
}
