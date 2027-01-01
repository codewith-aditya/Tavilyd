// Package research implements the Tavily-compatible deep-research endpoint:
// plan, search, read, reflect and write a cited report with a self-hosted LLM.
package research

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/astralabs/tavilyd/internal/security"
)

// Status values for a research job.
const (
	StatusPending    = "pending"
	StatusInProgress = "in_progress"
	StatusCompleted  = "completed"
	StatusFailed     = "failed"
)

// ErrNotFound is returned for unknown job ids.
var ErrNotFound = errors.New("research job not found")

// ErrBusy is the umbrella: a caller that only checks "is the service busy" keeps
// working, and the API keeps answering 429 for it.
var ErrBusy = errors.New("research busy")

// ErrBusyKeyLimit is one condition behind that 429: this credential already has its
// allowed number of research jobs running.
var ErrBusyKeyLimit = errors.New("research key limit reached")

// ErrBusyQueue is the other, and it is a different thing: the backlog itself is full,
// so the answer is "retry shortly" rather than "wait for your own job".
var ErrBusyQueue = errors.New("research queue full")

// BusyKind says which of those two happened.
type BusyKind int

const (
	// BusyKeyLimit means the caller's own jobs are the reason for the refusal.
	BusyKeyLimit BusyKind = iota + 1
	// BusyQueue means the shared backlog is the reason, whatever the caller is doing.
	BusyQueue
)

// BusyError carries the numbers behind a refusal.
//
// A 429 that says "queue is full" when the real reason is "you already have two jobs
// running" sends the caller to the wrong remedy: one waits, the other should stop
// firing. The counts live here so the response can name the limit, the current value,
// and what to do about it.
type BusyError struct {
	Kind BusyKind
	// InFlight and Limit describe BusyKeyLimit.
	InFlight int
	Limit    int
	// Depth and QueueLimit describe BusyQueue.
	Depth      int
	QueueLimit int
}

// Error is the short form, used in logs.
func (e *BusyError) Error() string {
	if e == nil {
		return ErrBusy.Error()
	}
	switch e.Kind {
	case BusyKeyLimit:
		return "research key limit reached"
	case BusyQueue:
		return "research queue full"
	default:
		return ErrBusy.Error()
	}
}

// Is keeps both checks working: errors.Is(err, ErrBusy) for the umbrella, and
// errors.Is(err, ErrBusyKeyLimit) or ErrBusyQueue for the specific reason.
func (e *BusyError) Is(target error) bool {
	if target == ErrBusy {
		return true
	}
	if e == nil {
		return false
	}
	switch e.Kind {
	case BusyKeyLimit:
		return target == ErrBusyKeyLimit
	case BusyQueue:
		return target == ErrBusyQueue
	}
	return false
}

// Reason is the stable label for metrics and log lines.
func (e *BusyError) Reason() string {
	if e != nil && e.Kind == BusyKeyLimit {
		return "key_limit"
	}
	return "queue_full"
}

// Message is what a customer reads: the limit, the numbers, and the remedy.
func (e *BusyError) Message() string {
	if e == nil {
		return "research is busy; retry shortly"
	}
	switch e.Kind {
	case BusyKeyLimit:
		return fmt.Sprintf("this key already has %d research job(s) running (limit %d): wait for one to finish, or raise RESEARCH_MAX_JOBS_PER_KEY",
			e.InFlight, e.Limit)
	case BusyQueue:
		return fmt.Sprintf("research backlog is full (%d waiting, limit %d): retry shortly",
			e.Depth, e.QueueLimit)
	default:
		return "research is busy; retry shortly"
	}
}

// RetryAfter is what the 429 advertises. A key limit clears when the caller's own job
// finishes - minutes, not milliseconds - so the short promise belongs to the backlog.
func (e *BusyError) RetryAfter() time.Duration {
	if e != nil && e.Kind == BusyKeyLimit {
		return 10 * time.Second
	}
	return 2 * time.Second
}

// ErrUnavailable means job state cannot be persisted (Redis down).
var ErrUnavailable = errors.New("research store unavailable")

// Source is one fetched page in the source table.
type Source struct {
	ID      int     `json:"id"`
	Title   string  `json:"title"`
	URL     string  `json:"url"`
	Snippet string  `json:"-"`
	Notes   string  `json:"-"`
	Score   float64 `json:"score,omitempty"`
	Favicon *string `json:"favicon,omitempty"`
	Read    bool    `json:"-"`
	// Via names how this source entered the job. Empty means a search result;
	// "browse" means the browsing runtime opened or followed its way to the page.
	Via string `json:"via,omitempty"`
	// Injection is the security.ScanInjection report for a page the browser read.
	// It names the patterns that matched, never the payload, and it travels with
	// the source so a reader of GET /research/{id} can tell an annotated page from
	// a clean one. It is nil for pages that were not browsed or looked clean.
	Injection *security.Injection `json:"injection,omitempty"`
}

// Job is the stored research request/result.
type Job struct {
	ID             string         `json:"request_id"`
	Input          string         `json:"input"`
	Model          string         `json:"model"`
	CitationFormat string         `json:"citation_format"`
	Stream         bool           `json:"-"`
	Schema         map[string]any `json:"-"`
	OutputLength   string         `json:"-"`
	Files          []File         `json:"-"`
	IncludeDomains []string       `json:"-"`
	ExcludeDomains []string       `json:"-"`
	// Browse asks the agent to drive a bounded browser session in addition to
	// search/extract. It is honoured only when the process has a browse pool;
	// otherwise the job runs the search-only loop and BrowseFallback says why.
	Browse bool `json:"browse,omitempty"`
	// BrowseSteps is how many browser actions the job charged against
	// BROWSE_MAX_STEPS, summed over its sessions.
	BrowseSteps int `json:"browse_steps,omitempty"`
	// BrowseFallback is set when browsing was requested but produced no evidence,
	// and names the reason ("browser not configured", "host_blocked", ...). An
	// empty value means browsing was not requested or it worked.
	BrowseFallback string          `json:"browse_fallback,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	Status         string          `json:"status"`
	Content        string          `json:"content,omitempty"`
	ContentJSON    json.RawMessage `json:"content_json,omitempty"`
	Sources        []Source        `json:"sources,omitempty"`
	Error          string          `json:"error,omitempty"`
	ResponseTime   float64         `json:"response_time"`
	Key            string          `json:"-"`
	Round          int             `json:"round,omitempty"`
	LLMCalls       int             `json:"llm_calls,omitempty"`
	PagesRead      int             `json:"pages_read,omitempty"`
	Tokens         int             `json:"tokens,omitempty"`

	// SessionID is the caller's opaque session string, kept so that
	// GET /research/{request_id} can echo it back long after the create request is
	// gone. It is metadata: the manager never routes, schedules or keys on it.
	SessionID string `json:"session_id,omitempty"`
}

// JobWriter applies a mutation to a job while the manager holds the lock that
// protects it. Everything that writes to a live job goes through one of these,
// because the same job is read by GET /research/{id}, by the SSE handler and by the
// eviction sweeper - from other goroutines.
//
// Pass nil where there is a single owner (tests, one-shot helpers): the helper then
// applies the mutation directly.
type JobWriter func(fn func(*Job))

// Clone returns a copy the caller may keep after the lock is released.
//
// It is deep enough for the fields the engine rewrites in place: the sources slice
// and the raw JSON body. Strings are immutable, so copying the struct's string
// headers is enough for them. Without this, a reader holding a "copy" would still
// share the backing array of Sources with the job that is still being written.
func (j *Job) Clone() *Job {
	if j == nil {
		return nil
	}
	cp := *j
	if j.Sources != nil {
		cp.Sources = append([]Source(nil), j.Sources...)
	}
	if j.ContentJSON != nil {
		cp.ContentJSON = append(cp.ContentJSON[:0:0], j.ContentJSON...)
	}
	if j.Files != nil {
		cp.Files = append([]File(nil), j.Files...)
	}
	if j.IncludeDomains != nil {
		cp.IncludeDomains = append([]string(nil), j.IncludeDomains...)
	}
	if j.ExcludeDomains != nil {
		cp.ExcludeDomains = append([]string(nil), j.ExcludeDomains...)
	}
	return &cp
}

// File is an uploaded text source.
type File struct {
	Name    string
	Content string
}

// Event is one SSE event.
type Event struct {
	Type         string   `json:"type"` // progress | source | delta | done | error
	Stage        string   `json:"stage,omitempty"`
	Detail       string   `json:"detail,omitempty"`
	Source       *Source  `json:"source,omitempty"`
	Delta        string   `json:"content,omitempty"`
	Sources      []Source `json:"sources,omitempty"`
	ResponseTime float64  `json:"response_time,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// Tier budgets.
type Tier struct {
	Name     string
	Rounds   int
	Queries  int
	Pages    int
	Deadline time.Duration
	// Synthesis bounds the final write call. Zero falls back to a safe default
	// so a Tier built by a test keeps working without the manager.
	Synthesis   time.Duration
	MaxLLM      int
	MaxTokens   int
	ReportMin   int
	ReportMax   int
	SearchDepth string
}

// writeJob applies one mutation, either through the caller's writer or directly when
// there is a single owner. One helper keeps the nil check out of every call site.
func writeJob(apply JobWriter, job *Job, fn func(*Job)) {
	if apply != nil {
		apply(fn)
		return
	}
	fn(job)
}
