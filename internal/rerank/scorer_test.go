package rerank

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sony/gobreaker"

	"github.com/astralabs/tavilyd/internal/observability"
)

// fakeTEI is a TEI /rerank stub. fail makes every batch answer 500, which is the
// failure the fallback exists for.
func fakeTEI(t *testing.T, fail bool, score func(i, n int) float64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if fail {
			http.Error(w, "gpu is on fire", http.StatusInternalServerError)
			return
		}
		var req rerankRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		out := make([]rerankScore, 0, len(req.Texts))
		for i := range req.Texts {
			out = append(out, rerankScore{Index: i, Score: score(i, len(req.Texts))})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// teiClientFor builds a client pointed at srv with the same knobs the
// constructor sets from config.
func teiClientFor(srv *httptest.Server) *TEIClient {
	return &TEIClient{
		base: srv.URL, http: srv.Client(), timeout: 2 * time.Second, maxBatch: 16, parallelism: 2,
		breaker: gobreaker.NewCircuitBreaker(gobreaker.Settings{Name: "test"}),
	}
}

func testScorer(primary *TEIClient) *Scorer {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewScorer(primary, log, observability.NewMetrics())
}

func TestRerankWithMetaReportsGPU(t *testing.T) {
	srv := fakeTEI(t, false, func(i, n int) float64 { return 0.9 - float64(i)*0.1 })
	sc := testScorer(teiClientFor(srv))

	res, err := sc.RerankWithMeta(context.Background(), "query", []string{"a", "b", "c"})
	if err != nil {
		t.Fatalf("rerank: %v", err)
	}
	if res.Meta.Engine != EngineTEI || res.Meta.Degraded || res.Meta.Reason != "" {
		t.Fatalf("meta = %+v, want tei and not degraded", res.Meta)
	}
	if len(res.Scores) != 3 || res.Scores[0] != 0.9 {
		t.Fatalf("scores = %v", res.Scores)
	}
	// The historical wrapper must return exactly the same scores.
	wrapped, err := sc.Rerank(context.Background(), "query", []string{"a", "b", "c"})
	if err != nil || len(wrapped) != 3 || wrapped[0] != res.Scores[0] {
		t.Fatalf("wrapper scores = %v (err %v)", wrapped, err)
	}
	if sc.Degraded() {
		t.Fatal("a healthy GPU pass must not leave the process degraded")
	}
}

func TestRerankWithMetaReportsBM25Fallback(t *testing.T) {
	srv := fakeTEI(t, true, nil)
	sc := testScorer(teiClientFor(srv))
	docs := []string{"distributed search backends", "sourdough bread", "distributed indexing"}

	res, err := sc.RerankWithMeta(context.Background(), "distributed search", docs)
	if err != nil {
		t.Fatalf("rerank must not fail when BM25 can answer: %v", err)
	}
	if res.Meta.Engine != EngineBM25 || !res.Meta.Degraded || res.Meta.Reason != ReasonTEIUnavailable {
		t.Fatalf("meta = %+v, want bm25/tei_unavailable and degraded", res.Meta)
	}
	want := NewBM25().Score("distributed search", docs)
	for i := range want {
		if res.Scores[i] != want[i] {
			t.Fatalf("fallback scores = %v, want %v", res.Scores, want)
		}
	}
	if !sc.Degraded() {
		t.Fatal("a fallback pass must leave the process latch degraded")
	}
}

func TestRerankWithMetaWithoutPrimaryIsLexical(t *testing.T) {
	sc := testScorer(nil)
	res, err := sc.RerankWithMeta(context.Background(), "q", []string{"a"})
	if err != nil {
		t.Fatalf("rerank: %v", err)
	}
	if res.Meta.Engine != EngineBM25 || !res.Meta.Degraded || res.Meta.Reason != ReasonTEIDisabled {
		t.Fatalf("meta = %+v, want bm25/tei_disabled", res.Meta)
	}
	if _, err := sc.RerankPrimary(context.Background(), "q", []string{"a"}); !errors.Is(err, ErrPrimaryUnavailable) {
		t.Fatalf("RerankPrimary without a GPU = %v, want ErrPrimaryUnavailable", err)
	}
}

func TestLexicalWithMeta(t *testing.T) {
	sc := testScorer(nil)
	res := sc.LexicalWithMeta("distributed search", []string{"distributed search", "bread"})
	if res.Meta.Engine != EngineBM25 || !res.Meta.Degraded || res.Meta.Reason != ReasonLexical {
		t.Fatalf("meta = %+v, want bm25/lexical", res.Meta)
	}
	if res.Scores[0] <= res.Scores[1] {
		t.Fatalf("lexical scores = %v", res.Scores)
	}
	if got := sc.LexicalWithMeta("q", nil); got.Meta.Engine != EngineNone {
		t.Fatalf("empty docs meta = %+v, want none", got.Meta)
	}
	if got, err := sc.RerankWithMeta(context.Background(), "q", nil); err != nil || got.Meta.Engine != EngineNone {
		t.Fatalf("empty rerank = %+v (err %v), want none", got.Meta, err)
	}
}

func TestRerankPrimaryNeverSubstitutesBM25(t *testing.T) {
	srv := fakeTEI(t, true, nil)
	sc := testScorer(teiClientFor(srv))
	scores, err := sc.RerankPrimary(context.Background(), "q", []string{"a", "b"})
	if err == nil {
		t.Fatal("RerankPrimary must report an unavailable GPU, not fall back")
	}
	if scores != nil {
		t.Fatalf("scores = %v, want nil on failure", scores)
	}

	ok := fakeTEI(t, false, func(i, n int) float64 { return 0.5 + float64(i)*0.01 })
	healthy := testScorer(teiClientFor(ok))
	scores, err = healthy.RerankPrimary(context.Background(), "q", []string{"a", "b"})
	if err != nil || len(scores) != 2 || scores[1] <= scores[0] {
		t.Fatalf("healthy primary = %v (err %v)", scores, err)
	}
	// The debug path must not mark the process degraded: it is a measurement, not
	// a fallback.
	if healthy.Degraded() {
		t.Fatal("a successful primary-only pass must not set the degraded latch")
	}
}

// TestRerankMetaIsPerCall is the regression for the reason this metadata is
// returned instead of stored: a Scorer answering a healthy request must never
// report another request's fallback, even under concurrency.
func TestRerankMetaIsPerCall(t *testing.T) {
	healthyTEI := fakeTEI(t, false, func(i, n int) float64 { return 0.8 })
	brokenTEI := fakeTEI(t, true, nil)
	healthy := testScorer(teiClientFor(healthyTEI))
	broken := testScorer(teiClientFor(brokenTEI))

	var wg sync.WaitGroup
	errs := make(chan string, 128)
	for i := 0; i < 64; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			res, err := healthy.RerankWithMeta(context.Background(), "q", []string{"a", "b"})
			if err != nil {
				errs <- "healthy call failed: " + err.Error()
				return
			}
			if res.Meta.Engine != EngineTEI || res.Meta.Degraded {
				errs <- "healthy call reported " + string(res.Meta.Engine) + " reason=" + res.Meta.Reason
			}
		}()
		go func() {
			defer wg.Done()
			res, err := broken.RerankWithMeta(context.Background(), "q", []string{"a", "b"})
			if err != nil {
				errs <- "broken call failed: " + err.Error()
				return
			}
			if res.Meta.Engine != EngineBM25 || !res.Meta.Degraded || res.Meta.Reason != ReasonTEIUnavailable {
				errs <- "broken call reported " + string(res.Meta.Engine)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}
