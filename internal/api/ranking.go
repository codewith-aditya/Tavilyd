package api

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/astralabs/tavilyd/internal/rerank"
)

// Response headers that publish how a /search (and /exa/search) response was
// ranked. They are derived from the provenance returned by the scoring call for
// this request, which is carried on the payload: nothing on the Server records a
// "last call", so two concurrent searches cannot swap answers.
const (
	headerRerankEngine   = "X-Rerank-Engine"
	headerRerankDegraded = "X-Rerank-Degraded"
	headerRerankReason   = "X-Rerank-Reason"
)

// Reasons for a ranking that is not the GPU cross-encoder. They are short because
// they travel in headers and log lines; each one names a distinct cause an
// operator can act on.
const (
	// reasonFastDepth: the caller asked for search_depth=fast, which is lexical
	// by design.
	reasonFastDepth = "fast_depth"
	// reasonDeadline: too little of the request budget was left for a network
	// round trip.
	reasonDeadline = "deadline"
	// reasonNoPages: no page could be extracted, so results are discovery
	// snippets with a constant score.
	reasonNoPages = "no_extracted_pages"
	// reasonNoCandidates: debug_ranking ran, but no passage reached the scoring
	// stage.
	reasonNoCandidates = "no_candidates"
)

// rankingInfo is how a payload's scores were produced. It rides with the payload
// (so a cache hit or snapshot replay reports the provenance of the ranking it
// serves) and is surfaced as X-Rerank-* headers, or as the `rerank` field of a
// streaming `done` event when headers are no longer writable.
type rankingInfo struct {
	Engine   string `json:"engine"`
	Degraded bool   `json:"degraded"`
	Reason   string `json:"reason,omitempty"`
}

// newRankingInfo converts one scoring call's provenance into the wire shape.
func newRankingInfo(m rerank.Meta) *rankingInfo {
	engine := string(m.Engine)
	if engine == "" {
		engine = string(rerank.EngineNone)
	}
	return &rankingInfo{Engine: engine, Degraded: m.Degraded, Reason: m.Reason}
}

// setRerankHeaders publishes the provenance of a response. A nil info means the
// request never reached a scorer (index_only, a replay of a snapshot captured by
// an older release), which is reported as "none" rather than left ambiguous.
func setRerankHeaders(w http.ResponseWriter, info *rankingInfo) {
	engine, degraded, reason := string(rerank.EngineNone), false, ""
	if info != nil {
		if info.Engine != "" {
			engine = info.Engine
		}
		degraded, reason = info.Degraded, info.Reason
	}
	w.Header().Set(headerRerankEngine, engine)
	w.Header().Set(headerRerankDegraded, strconv.FormatBool(degraded))
	if reason != "" {
		w.Header().Set(headerRerankReason, reason)
	}
}

// rankCapture collects the passages the ranking step actually scored, so
// debug_ranking can re-score exactly that set with both backends. One instance is
// allocated per request and handed to the ranking call; it is never stored on the
// Server, so concurrent requests cannot see each other's candidates.
type rankCapture struct {
	urls  []string
	texts []string
}

// add records one scored passage. A nil capture is a normal request and costs
// nothing.
func (c *rankCapture) add(url, text string) {
	if c == nil {
		return
	}
	c.urls = append(c.urls, url)
	c.texts = append(c.texts, text)
}

// rankingComparison scores the captured passages with the GPU cross-encoder and
// with BM25 on the same input. It never touches the ranked results: the response
// order stays whatever the normal pipeline produced, which is what makes the
// comparison a measurement instead of a behaviour change.
func (s *Server) rankingComparison(ctx context.Context, query string, capture *rankCapture) *RankingCompare {
	cmp := &RankingCompare{GPUTop3: []RankingCandidate{}, BM25Top3: []RankingCandidate{}}
	if capture == nil || len(capture.texts) == 0 {
		cmp.Reason = reasonNoCandidates
		return cmp
	}
	cmp.BM25Top3 = topRanked(s.scorer.Lexical(query, capture.texts), capture.urls, rankingCompareDepth)
	// The debug leg is the only extra GPU pass this feature adds, and it is
	// opt-in and admin-only. Skipping a doomed round trip when the request budget
	// is nearly spent keeps a slow debug call from turning into a timeout.
	if remaining(ctx) < debugRankingMinBudget {
		cmp.Reason = reasonDeadline
		return cmp
	}
	gpu, err := s.scorer.RerankPrimary(ctx, query, capture.texts)
	if err != nil {
		cmp.Reason = comparisonReason(ctx, err)
		return cmp
	}
	cmp.GPUTop3 = topRanked(gpu, capture.urls, rankingCompareDepth)
	cmp.Overlap = rankedOverlap(cmp.GPUTop3, cmp.BM25Top3)
	return cmp
}

// rankingCompareDepth is how many entries each leg of the comparison reports.
const rankingCompareDepth = 3

// debugRankingMinBudget is the least request budget worth spending on the
// comparison pass. Below it the GPU leg is reported as a deadline instead of
// being attempted.
const debugRankingMinBudget = 250 * time.Millisecond

// comparisonReason maps the GPU leg's failure to a short, stable reason.
func comparisonReason(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, rerank.ErrPrimaryUnavailable):
		return rerank.ReasonTEIDisabled
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), ctx.Err() != nil:
		return reasonDeadline
	default:
		return rerank.ReasonTEIUnavailable
	}
}

// topRanked orders candidates by score, descending, and keeps the first
// occurrence of each URL: one page contributes several passages to a batch, and
// the comparison is about documents. Ties keep candidate order so the same
// request always reports the same list.
func topRanked(scores []float64, urls []string, n int) []RankingCandidate {
	out := make([]RankingCandidate, 0, n)
	if n <= 0 || len(scores) == 0 || len(urls) == 0 {
		return out
	}
	idx := make([]int, len(scores))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return scores[idx[a]] > scores[idx[b]] })
	seen := make(map[string]struct{}, n)
	for _, i := range idx {
		if i >= len(urls) || urls[i] == "" {
			continue
		}
		if _, dup := seen[urls[i]]; dup {
			continue
		}
		seen[urls[i]] = struct{}{}
		out = append(out, RankingCandidate{URL: urls[i], Score: round4(scores[i])})
		if len(out) == n {
			break
		}
	}
	return out
}

// rankedOverlap counts the URLs the two top-N lists share.
func rankedOverlap(a, b []RankingCandidate) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	set := make(map[string]struct{}, len(a))
	for _, x := range a {
		set[x.URL] = struct{}{}
	}
	n := 0
	for _, y := range b {
		if _, ok := set[y.URL]; ok {
			n++
		}
	}
	return n
}
