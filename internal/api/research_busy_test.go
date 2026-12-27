package api

// The two research refusals have to be distinguishable from the outside.
//
// Before this, "research queue is full" covered both "your key already has its jobs
// running" and "the shared backlog is full". A caller that waits when it should stop
// firing (or the other way round) is a support ticket, so the response now carries the
// reason, the numbers, a retry hint, and a metric.

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/research"
)

// busyStub is a ResearchManager whose Create always fails with the configured error.
type busyStub struct{ err error }

func (b busyStub) Create(context.Context, *research.Job) (<-chan research.Event, func(), error) {
	return nil, func() {}, b.err
}

func (b busyStub) Get(context.Context, string) (*research.Job, error) {
	return nil, research.ErrNotFound
}

func (b busyStub) Cancel(string) {}

// researchServer wires just enough for the create handler.
func researchServer(t *testing.T, err error) (*Server, *observability.Metrics) {
	t.Helper()
	metrics := observability.NewMetrics()
	srv := NewServer(Deps{
		Config: &config.Config{
			RequestDeadline:      time.Second,
			ResearchCreateStatus: http.StatusOK,
			MaxBodyBytes:         1 << 20,
		},
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:  metrics,
		Research: busyStub{err: err},
	})
	return srv, metrics
}

// researchRejectedCount reads one counter value out of the registry.
//
// Gathering beats pulling in a helper dependency for a number this small, and it also
// proves the metric is actually registered where Prometheus will scrape it.
func researchRejectedCount(t *testing.T, metrics *observability.Metrics, reason string) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		if family.GetName() != "tavilyd_research_rejected_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "reason" && label.GetValue() == reason {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func postResearch(t *testing.T, srv *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/research", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.HandleResearchCreate(rec, req)
	return rec
}

func TestResearchKeyLimitAndQueueFullReadDifferently(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantInBody []string
		wantReason string
		wantRetry  string
		metric     string
	}{
		{
			name:       "key limit",
			err:        &research.BusyError{Kind: research.BusyKeyLimit, InFlight: 2, Limit: 2},
			wantInBody: []string{"already has 2 research job", "limit 2", "RESEARCH_MAX_JOBS_PER_KEY"},
			wantReason: "key_limit",
			wantRetry:  "10",
			metric:     "key_limit",
		},
		{
			name:       "backlog full",
			err:        &research.BusyError{Kind: research.BusyQueue, Depth: 16, QueueLimit: 16},
			wantInBody: []string{"backlog is full", "16 waiting", "retry shortly"},
			wantReason: "queue_full",
			wantRetry:  "2",
			metric:     "queue_full",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, metrics := researchServer(t, tc.err)
			rec := postResearch(t, srv, `{"input":"raft consensus","model":"mini"}`)

			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429: %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			for _, want := range tc.wantInBody {
				if !strings.Contains(body, want) {
					t.Fatalf("body = %s, want it to mention %q", body, want)
				}
			}
			if got := rec.Header().Get("Retry-After"); got != tc.wantRetry {
				t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetry)
			}
			if got := rec.Header().Get(researchReasonHeader); got != tc.wantReason {
				t.Fatalf("%s = %q, want %q", researchReasonHeader, got, tc.wantReason)
			}
			// The metric must count the refusal under the same label the header shows.
			if got := researchRejectedCount(t, metrics, tc.metric); got != 1 {
				t.Fatalf("metric for %q = %v, want 1", tc.metric, got)
			}
			if got := researchRejectedCount(t, metrics, "the-other-one"); got != 0 {
				t.Fatalf("unrelated reason counted %v refusals", got)
			}
		})
	}
}

// The same 429 text used to be the only signal, so this pins that the two differ.
func TestResearchRefusalMessagesAreNotTheSame(t *testing.T) {
	keySrv, _ := researchServer(t, &research.BusyError{Kind: research.BusyKeyLimit, InFlight: 1, Limit: 1})
	queueSrv, _ := researchServer(t, &research.BusyError{Kind: research.BusyQueue, Depth: 16, QueueLimit: 16})

	keyBody := postResearch(t, keySrv, `{"input":"q","model":"mini"}`).Body.String()
	queueBody := postResearch(t, queueSrv, `{"input":"q","model":"mini"}`).Body.String()
	if keyBody == queueBody {
		t.Fatalf("both refusals answered %s", keyBody)
	}
}

// A storage outage is not a rate limit: it must stay 503 and carry no retry hint.
func TestResearchStoreOutageStaysServiceUnavailable(t *testing.T) {
	srv, metrics := researchServer(t, research.ErrUnavailable)
	rec := postResearch(t, srv, `{"input":"q","model":"mini"}`)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "" {
		t.Fatalf("Retry-After = %q on a 503, want none", got)
	}
	if got := rec.Header().Get(researchReasonHeader); got != "" {
		t.Fatalf("%s = %q on a 503, want none", researchReasonHeader, got)
	}
	if got := researchRejectedCount(t, metrics, "key_limit"); got != 0 {
		t.Fatalf("a storage outage was counted as a rate limit: %v", got)
	}
}
