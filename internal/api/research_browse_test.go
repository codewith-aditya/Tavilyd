package api

// "browse": true is a request, not a promise, so what the API owes a caller is:
// the flag survives the wire in both directions, the job carries it, and the
// answer says what the browser did or why it could not.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/research"
)

// browseRecorder is a ResearchManager that keeps the job it was asked to run.
type browseRecorder struct {
	mu  sync.Mutex
	job *research.Job
	get *research.Job
}

func (b *browseRecorder) Create(_ context.Context, job *research.Job) (<-chan research.Event, func(), error) {
	job.Status = research.StatusPending
	job.CreatedAt = time.Now().UTC()
	b.mu.Lock()
	b.job = job
	b.mu.Unlock()
	ch := make(chan research.Event)
	return ch, func() {}, nil
}

func (b *browseRecorder) Get(context.Context, string) (*research.Job, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.get == nil {
		return nil, research.ErrNotFound
	}
	return b.get.Clone(), nil
}

func (b *browseRecorder) Cancel(string) {}

func (b *browseRecorder) created() *research.Job {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.job
}

// browseServer wires just enough for the research handlers.
func browseServer(t *testing.T, mgr ResearchManager) *Server {
	t.Helper()
	return NewServer(Deps{
		Config: &config.Config{
			RequestDeadline:      time.Second,
			ResearchCreateStatus: http.StatusOK,
			MaxBodyBytes:         1 << 20,
		},
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Research: mgr,
	})
}

// The flag round-trips through the request struct and is accepted by validation.
func TestResearchRequestBrowseRoundTrip(t *testing.T) {
	var req ResearchRequest
	if err := json.Unmarshal([]byte(`{"input":"raft consensus","browse":true}`), &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !req.Browse {
		t.Fatal("browse was not decoded")
	}
	if err := req.validate(); err != nil {
		t.Fatalf("validate rejected browse: %v", err)
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var back ResearchRequest
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("re-decode: %v", err)
	}
	if !back.Browse {
		t.Fatalf("browse did not survive a round-trip: %s", raw)
	}
	// The default stays false, and validation is unchanged around it.
	var plain ResearchRequest
	if err := json.Unmarshal([]byte(`{"input":"raft consensus"}`), &plain); err != nil {
		t.Fatal(err)
	}
	if plain.Browse {
		t.Fatal("browse defaulted to true")
	}
	missingInput := ResearchRequest{Browse: true}
	if err := missingInput.validate(); err == nil {
		t.Fatal("browse made an empty input valid")
	}
}

// A stored job keeps the flag and the outcome in its JSON.
func TestResearchJobJSONCarriesBrowse(t *testing.T) {
	blob, err := json.Marshal(&research.Job{ID: "j1", Browse: true, BrowseSteps: 3, BrowseFallback: "host_blocked"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"browse":true`, `"browse_steps":3`, `"browse_fallback":"host_blocked"`} {
		if !strings.Contains(string(blob), want) {
			t.Fatalf("job JSON %s is missing %s", blob, want)
		}
	}
	plain, err := json.Marshal(&research.Job{ID: "j2"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), `"browse"`) {
		t.Fatalf("a search-only job advertises browsing: %s", plain)
	}
}

// POST /research with browse: true answers with the job and echoes the flag.
func TestResearchCreateEchoesBrowse(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		want   bool
		echoed bool
	}{
		{name: "asked for", body: `{"input":"raft consensus","model":"mini","browse":true}`, want: true, echoed: true},
		{name: "not asked for", body: `{"input":"raft consensus","model":"mini"}`, want: false, echoed: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &browseRecorder{}
			srv := browseServer(t, rec)
			res := postResearch(t, srv, tc.body)
			if res.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", res.Code, res.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			_, echoed := body["browse"]
			if echoed != tc.echoed {
				t.Fatalf("browse echoed = %v, want %v (body %s)", echoed, tc.echoed, res.Body.String())
			}
			if tc.echoed && body["browse"] != true {
				t.Fatalf("browse = %v, want true", body["browse"])
			}
			job := rec.created()
			if job == nil {
				t.Fatal("the handler did not create a job")
			}
			if job.Browse != tc.want {
				t.Fatalf("job.Browse = %v, want %v", job.Browse, tc.want)
			}
		})
	}
}

// GET /research/{id} reports what the browser did, or why it could not.
func TestResearchGetReportsBrowseOutcome(t *testing.T) {
	rec := &browseRecorder{get: &research.Job{
		ID: "job-browse", Input: "raft consensus", Model: "mini", Status: research.StatusCompleted,
		Content: "Report [1]", Browse: true, BrowseSteps: 4, BrowseFallback: "host_blocked",
		Sources: []research.Source{{ID: 1, Title: "docs", URL: "https://docs.example/guide", Via: "browse"}},
	}}
	srv := browseServer(t, rec)
	req := httptest.NewRequest(http.MethodGet, "/research/job-browse", nil)
	req.SetPathValue("request_id", "job-browse")
	writeRec := httptest.NewRecorder()
	srv.HandleResearchGet(writeRec, req)
	if writeRec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", writeRec.Code, writeRec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(writeRec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["browse"] != true || body["browse_fallback"] != "host_blocked" {
		t.Fatalf("browse outcome missing from %s", writeRec.Body.String())
	}
	if steps, ok := body["browse_steps"].(float64); !ok || steps != 4 {
		t.Fatalf("browse_steps = %v, want 4", body["browse_steps"])
	}
	sources, ok := body["sources"].([]any)
	if !ok || len(sources) != 1 {
		t.Fatalf("sources = %v", body["sources"])
	}
	if via := sources[0].(map[string]any)["via"]; via != "browse" {
		t.Fatalf("source via = %v, want browse", via)
	}
}
