package rerank

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"

	"github.com/astralabs/tavilyd/internal/observability"
)

// Engine names the scorer that produced a set of scores.
type Engine string

const (
	// EngineTEI is the GPU cross-encoder served by text-embeddings-inference.
	EngineTEI Engine = "tei"
	// EngineBM25 is the in-process lexical fallback.
	EngineBM25 Engine = "bm25"
	// EngineNone means no scorer ran: an empty batch, or a caller that never
	// asked for ranking.
	EngineNone Engine = "none"
)

// Reasons published next to a non-GPU ranking. They are short on purpose: they
// travel in response headers and log lines, and the operator reading them wants
// the cause, not a sentence.
const (
	// ReasonTEIUnavailable means the GPU pass ran and failed (network, timeout,
	// HTTP error or an open circuit breaker).
	ReasonTEIUnavailable = "tei_unavailable"
	// ReasonTEIDisabled means the deployment has no GPU reranker wired at all.
	ReasonTEIDisabled = "tei_disabled"
	// ReasonLexical means the caller asked for BM25 explicitly.
	ReasonLexical = "lexical"
)

// ErrPrimaryUnavailable is returned by RerankPrimary when no GPU reranker is
// configured. Callers that need a comparison must see this instead of a silent
// substitution.
var ErrPrimaryUnavailable = errors.New("rerank: no GPU reranker configured")

// Meta is the provenance of one scoring call: which engine produced the scores,
// whether that is a degradation, and why. It is returned by value with the
// scores, never stored on the Scorer, so two concurrent requests cannot observe
// each other's outcome.
type Meta struct {
	Engine   Engine
	Degraded bool
	Reason   string
}

// Result is one scoring call: the scores plus their provenance.
type Result struct {
	Scores []float64
	Meta   Meta
}

// Scorer prefers the GPU cross-encoder and silently degrades to BM25.
type Scorer struct {
	primary  *TEIClient
	fallback *BM25
	log      *slog.Logger
	metrics  *observability.Metrics
	// degraded is a service-wide "we are running on the fallback" latch used for
	// logging and for operators polling Degraded(). It is deliberately not the
	// source of any per-request answer: RerankWithMeta returns provenance with
	// the scores instead.
	degraded atomic.Bool
	// missingLogged keeps the "no GPU reranker configured" warning to one line
	// without marking a deliberate BM25-only deployment as degraded.
	missingLogged atomic.Bool
}

// NewScorer wires the primary and fallback scorers.
func NewScorer(primary *TEIClient, log *slog.Logger, m *observability.Metrics) *Scorer {
	return &Scorer{primary: primary, fallback: NewBM25(), log: log, metrics: m}
}

// Rerank scores docs and keeps the historical signature. It is a wrapper over
// RerankWithMeta for callers that do not report provenance.
func (s *Scorer) Rerank(ctx context.Context, query string, docs []string) ([]float64, error) {
	res, err := s.RerankWithMeta(ctx, query, docs)
	return res.Scores, err
}

// RerankWithMeta scores docs and reports how the scores were produced. It only
// returns an error if both backends fail (the BM25 path is in-process and cannot
// fail in practice).
func (s *Scorer) RerankWithMeta(ctx context.Context, query string, docs []string) (Result, error) {
	if len(docs) == 0 {
		return Result{Meta: Meta{Engine: EngineNone}}, nil
	}
	if s.primary != nil {
		scores, err := s.primary.Rerank(ctx, query, docs)
		if err == nil {
			if s.degraded.Swap(false) && s.log != nil {
				s.log.Info("reranker recovered, leaving degraded mode")
			}
			if s.metrics != nil {
				s.metrics.RerankCalls.WithLabelValues("tei", "ok").Inc()
			}
			return Result{Scores: scores, Meta: Meta{Engine: EngineTEI}}, nil
		}
		first := s.degraded.Swap(true)
		if s.log != nil {
			if first {
				s.log.Warn("reranker unavailable, falling back to BM25 for this and following requests", "error", err)
			} else {
				s.log.Debug("reranker still unavailable", "error", err)
			}
		}
		if s.metrics != nil {
			s.metrics.RerankCalls.WithLabelValues("tei", "error").Inc()
		}
		return Result{
			Scores: s.fallback.Score(query, docs),
			Meta:   Meta{Engine: EngineBM25, Degraded: true, Reason: ReasonTEIUnavailable},
		}, nil
	}
	s.logMissingPrimary()
	if s.metrics != nil {
		s.metrics.RerankCalls.WithLabelValues("bm25", "ok").Inc()
	}
	return Result{
		Scores: s.fallback.Score(query, docs),
		Meta:   Meta{Engine: EngineBM25, Degraded: true, Reason: ReasonTEIDisabled},
	}, nil
}

// RerankPrimary scores docs with the GPU cross-encoder only: it never falls back
// to BM25, so a caller comparing backends can report an unavailable GPU instead
// of silently comparing BM25 with itself. The call is counted in the same
// tavilyd_rerank_calls_total series as the normal path because it is a real GPU
// round trip whose failures an operator wants to see.
func (s *Scorer) RerankPrimary(ctx context.Context, query string, docs []string) ([]float64, error) {
	if s.primary == nil {
		return nil, ErrPrimaryUnavailable
	}
	if len(docs) == 0 {
		return []float64{}, nil
	}
	scores, err := s.primary.Rerank(ctx, query, docs)
	if err != nil {
		if s.metrics != nil {
			s.metrics.RerankCalls.WithLabelValues("tei", "error").Inc()
		}
		return nil, err
	}
	if s.metrics != nil {
		s.metrics.RerankCalls.WithLabelValues("tei", "ok").Inc()
	}
	return scores, nil
}

// Lexical scores docs with BM25 only (used when the deadline leaves no time for
// a network round-trip). The provenance says BM25 on purpose: a caller that
// reports it can tell a deliberate lexical ranking from a GPU failure.
func (s *Scorer) Lexical(query string, docs []string) []float64 {
	return s.LexicalWithMeta(query, docs).Scores
}

// LexicalWithMeta is Lexical plus the provenance of the call.
func (s *Scorer) LexicalWithMeta(query string, docs []string) Result {
	if len(docs) == 0 {
		return Result{Meta: Meta{Engine: EngineNone}}
	}
	return Result{
		Scores: s.fallback.Score(query, docs),
		Meta:   Meta{Engine: EngineBM25, Degraded: true, Reason: ReasonLexical},
	}
}

// logMissingPrimary warns once per process that every search will be lexical,
// which is a deployment choice worth a line in the log.
func (s *Scorer) logMissingPrimary() {
	if s.log == nil || s.missingLogged.Swap(true) {
		return
	}
	s.log.Warn("no GPU reranker configured, ranking lexically with BM25")
}

// Degraded reports whether the last call used the fallback. It is a process-wide
// latch for logs and operator probes; per-request provenance comes from
// RerankWithMeta.
func (s *Scorer) Degraded() bool { return s.degraded.Load() }

// BM25Only reports whether no cross-encoder is wired at all, which is what
// RERANK_PROVIDER=none builds: ranking is lexical by configuration, not because
// the reranker failed.
func (s *Scorer) BM25Only() bool { return s == nil || s.primary == nil }

// Health reports reranker status for /health.
func (s *Scorer) Health(ctx context.Context) (string, error) {
	if s.primary == nil {
		return "degraded", nil
	}
	if err := s.primary.Health(ctx); err != nil {
		return "degraded", err
	}
	return "ok", nil
}
