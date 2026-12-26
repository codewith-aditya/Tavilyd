package research

import (
	"sort"
	"time"
)

// Sweep pacing. The interval is derived from the job TTL and clamped, so a 1m
// TTL still gets several sweeps per TTL while a multi-hour one does not walk a
// large map every few seconds.
const (
	sweepMin  = 10 * time.Second
	sweepMax  = time.Minute
	sweepIdle = 30 * time.Second
)

// terminal reports whether a status can no longer change. Only terminal jobs
// are candidates for eviction: they are the ones the Redis copy can stand in
// for.
func terminal(status string) bool {
	return status == StatusCompleted || status == StatusFailed
}

// recordFinishLocked stamps the moment a job reached a terminal status, which
// is the only input to time-based eviction. Callers must hold m.mu.
//
// The stamp is kept beside m.jobs instead of on Job on purpose: a new Job field
// would change the JSON body of GET /research/{id} and its OpenAPI contract.
func (m *Manager) recordFinishLocked(job *Job) {
	if job == nil || !terminal(job.Status) {
		return
	}
	if m.finished == nil {
		m.finished = make(map[string]time.Time)
	}
	m.finished[job.ID] = time.Now().UTC()
}

// sweep drops finished jobs from the in-memory map, oldest first: everything
// that reached a terminal status at least RESEARCH_JOB_TTL ago, then — while the
// map is still over RESEARCH_MAX_JOBS — the oldest survivors until it fits.
// Both rules are disabled with 0.
//
// Pending and in-progress jobs are never touched (they are still reachable
// through the queue or a running worker), and neither is a finished job that
// still has a subscriber draining its deltas. The clock is a parameter so the
// decision is testable without timers.
//
// Eviction is a heap decision only. Get keeps falling back to m.store.Get, so
// GET /research/{id} for an evicted id behaves exactly as before until
// RESEARCH_RESULT_TTL expires the Redis copy.
func (m *Manager) sweep(now time.Time) int {
	if m == nil || m.cfg == nil {
		return 0
	}
	ttl, limit := m.cfg.ResearchJobTTL, m.cfg.ResearchMaxJobs
	if ttl <= 0 && limit <= 0 {
		return 0
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	type candidate struct {
		id      string
		fin     time.Time
		stamped bool // finish time known, so age can be judged at all
	}
	cands := make([]candidate, 0, len(m.jobs))
	for id, job := range m.jobs {
		if job == nil || !terminal(job.Status) {
			continue // queued or running: not ours to drop
		}
		if _, busy := m.active[id]; busy {
			continue
		}
		if len(m.subs[id]) > 0 {
			continue // an SSE client is still reading this job's events
		}
		fin, ok := m.finished[id]
		cands = append(cands, candidate{id: id, fin: fin, stamped: ok})
	}
	// Oldest first; the id breaks ties so a sweep over equal timestamps stays
	// reproducible instead of following map order.
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].fin.Equal(cands[j].fin) {
			return cands[i].fin.Before(cands[j].fin)
		}
		return cands[i].id < cands[j].id
	})

	removed := 0
	keep := cands
	if ttl > 0 {
		keep = cands[:0]
		for _, c := range cands {
			// An unstamped terminal job has no age to compare, so only the cap
			// may remove it.
			if c.stamped && now.Sub(c.fin) >= ttl {
				m.evictLocked(c.id)
				removed++
				continue
			}
			keep = append(keep, c)
		}
	}
	if limit > 0 {
		for _, c := range keep {
			if len(m.jobs) <= limit {
				break
			}
			m.evictLocked(c.id)
			removed++
		}
	}
	return removed
}

// evictLocked forgets one job in memory. The Redis record, the per-key counter
// and the job's own fields are left alone: the job is done, its key slot was
// released when it finished, and the store is what answers GET from now on.
func (m *Manager) evictLocked(id string) {
	delete(m.jobs, id)
	delete(m.finished, id)
	delete(m.subs, id)
}

// Stats reports the in-memory job count and how many jobs are running.
func (m *Manager) Stats() (jobs int, inFlight int) {
	if m == nil {
		return 0, 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.jobs), len(m.active)
}

// sweepInterval returns how often the sweeper runs: a quarter of the job TTL,
// clamped to [10s, 1m], and 30s when no rule can evict anything. A TTL of 0 with
// a cap set lands on the 10s floor, which is what keeps the cap meaningful.
func (m *Manager) sweepInterval() time.Duration {
	if m == nil || m.cfg == nil {
		return sweepIdle
	}
	if m.cfg.ResearchJobTTL <= 0 && m.cfg.ResearchMaxJobs <= 0 {
		return sweepIdle
	}
	d := m.cfg.ResearchJobTTL / 4
	if d < sweepMin {
		return sweepMin
	}
	if d > sweepMax {
		return sweepMax
	}
	return d
}

// sweeper evicts on a tick until Close cancels the root context. It logs only
// when a sweep removed something: silence is the healthy case.
func (m *Manager) sweeper() {
	defer m.wg.Done()
	if m.root == nil {
		return
	}
	t := time.NewTicker(m.sweepInterval())
	defer t.Stop()
	for {
		select {
		case <-m.root.Done():
			return
		case <-t.C:
			n := m.sweep(time.Now())
			if n == 0 {
				continue
			}
			jobs, inFlight := m.Stats()
			if m.log != nil {
				m.log.Info("research: evicted finished jobs", "evicted", n, "jobs", jobs, "in_flight", inFlight)
			}
		}
	}
}
