package main

// The ranking wiring is what makes the two-container profile work: with
// RERANK_PROVIDER=none there is no reranker container, so the scorer must be
// built with no cross-encoder at all. A non-nil TEI client pointed at a host
// that does not exist would make every rerank pay a failed round-trip before the
// BM25 fallback ran - correct results, but a latency tax on every search.

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/observability"
)

func TestBuildScorerHonoursRerankProvider(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	metrics := observability.NewMetrics()

	bm25 := buildScorer(&config.Config{RerankProvider: "none"}, log, metrics)
	if !bm25.BM25Only() {
		t.Fatal("RERANK_PROVIDER=none still wired a cross-encoder")
	}
	scores, err := bm25.Rerank(context.Background(), "go context cancellation", []string{
		"Go context cancellation: deadlines and cancellation propagation.",
		"A pineapple upside-down cake recipe.",
	})
	if err != nil {
		t.Fatalf("BM25 rerank failed: %v", err)
	}
	if len(scores) != 2 || scores[0] <= scores[1] {
		t.Fatalf("BM25 did not rank the matching document first: %v", scores)
	}
	if bm25.Degraded() {
		t.Fatal("a configured BM25-only scorer is not a degraded one")
	}

	tei := buildScorer(&config.Config{
		RerankProvider: "tei",
		TEIURL:         "http://127.0.0.1:1",
		TEITimeout:     250 * time.Millisecond,
		TEIMaxBatch:    8,
		TEIParallelism: 1,
		TEIModel:       "test-reranker",
		TEIBreaker: config.BreakerConfig{
			MaxRequests: 1, Interval: time.Second, Timeout: time.Second,
		},
	}, log, metrics)
	if tei.BM25Only() {
		t.Fatal("RERANK_PROVIDER=tei built no cross-encoder")
	}
	// An unreachable reranker still answers: the fallback is the documented
	// behaviour the full stack relies on.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fallback, err := tei.Rerank(ctx, "go context cancellation", []string{
		"Go context cancellation: deadlines and cancellation propagation.",
		"A pineapple upside-down cake recipe.",
	})
	if err != nil {
		t.Fatalf("rerank with an unreachable TEI returned an error instead of falling back: %v", err)
	}
	if len(fallback) != 2 || fallback[0] <= fallback[1] {
		t.Fatalf("BM25 fallback order wrong: %v", fallback)
	}
	if !tei.Degraded() {
		t.Fatal("the fallback was used but the scorer does not report degradation")
	}
}
