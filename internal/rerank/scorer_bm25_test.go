package rerank

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/astralabs/tavilyd/internal/observability"
)

// TestScorerBM25Only covers the configured lexical path: a Scorer built without
// a cross-encoder (RERANK_PROVIDER=none) ranks with BM25, says so through
// BM25Only, and never reports a fallback it did not take.
func TestScorerBM25Only(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := NewScorer(nil, log, observability.NewMetrics())

	if !s.BM25Only() {
		t.Fatal("a scorer with no primary is not BM25-only")
	}
	if s.Degraded() {
		t.Fatal("nothing failed, so the scorer must not be degraded")
	}

	docs := []string{
		"Make | Automation platform. Build workflows and integrations with make.com.",
		"How to make paneer at home: step-by-step recipe with milk and lemon.",
	}
	scores, err := s.Rerank(context.Background(), "how to make paneer at home", docs)
	if err != nil {
		t.Fatalf("BM25 rerank failed: %v", err)
	}
	if len(scores) != len(docs) {
		t.Fatalf("got %d scores for %d docs", len(scores), len(docs))
	}
	if !(scores[1] > scores[0]) {
		t.Fatalf("BM25 order wrong: %v", scores)
	}

	// No primary means nothing to dial: Health answers without an error. The
	// status stays "degraded" because there is no reranker in this profile.
	status, err := s.Health(context.Background())
	if err != nil {
		t.Fatalf("BM25-only health returned an error: %v", err)
	}
	if status != "degraded" {
		t.Fatalf("status = %q, want degraded", status)
	}
}
