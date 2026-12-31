package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// adminKey is the administrative credential these tests configure. It is
// deliberately long: config.LoadFrom rejects anything shorter than 16 bytes.
const adminKey = "admin-key-0123456789"

// failingTEI always fails /rerank, which is the state the BM25 fallback exists
// for. /health still answers so the deployment looks like a reranker that is up
// and erroring, which is the interesting case.
func failingTEI(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "gpu unavailable", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// fixtureScore derives a stable score from the page marker in the fixture text
// ("This article number 2 …", "Snippet 1 about …"). Scoring by content instead of
// batch position keeps the fake GPU deterministic even when discovery returns the
// candidates in a different order, which it is allowed to do.
func fixtureScore(text string) float64 {
	lower := strings.ToLower(text)
	for _, marker := range []string{"article number ", "snippet "} {
		idx := strings.Index(lower, marker)
		if idx < 0 {
			continue
		}
		field := strings.SplitN(strings.TrimSpace(lower[idx+len(marker):]), " ", 2)[0]
		if n, err := strconv.Atoi(field); err == nil && n >= 0 && n < 100 {
			// 0.80, 0.82, 0.84: ranked, and far above MIN_RESULT_SCORE so no
			// result is floored out and no backfill pass muddies the GPU counts.
			return 0.8 + 0.02*float64(n)
		}
	}
	return 0.5
}

// gpuTEI is a deterministic GPU stand-in: it prefers the higher page number, the
// reverse of the BM25 order (all fixture passages are lexically tied, so BM25
// keeps candidate order). It counts /rerank calls so a test can prove the extra
// pass happens only when debug_ranking asks for it.
func gpuTEI(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		calls.Add(1)
		var req struct {
			Query string   `json:"query"`
			Texts []string `json:"texts"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		out := make([]map[string]any, 0, len(req.Texts))
		for i, text := range req.Texts {
			out = append(out, map[string]any{"index": i, "score": fixtureScore(text)})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func decodeSearch(t *testing.T, res httpResult) SearchResponse {
	t.Helper()
	var out SearchResponse
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode %s: %v", res.body, err)
	}
	return out
}

func TestSearchRerankHeaders(t *testing.T) {
	t.Run("gpu", func(t *testing.T) {
		env := newTestEnv(t, nil)
		res := env.post(t, "/search", map[string]any{"query": "distributed search", "max_results": 3}, testKey)
		if res.status != http.StatusOK {
			t.Fatalf("status %d: %s", res.status, res.body)
		}
		if got := res.header.Get("X-Rerank-Engine"); got != "tei" {
			t.Fatalf("X-Rerank-Engine = %q, want tei", got)
		}
		if got := res.header.Get("X-Rerank-Degraded"); got != "false" {
			t.Fatalf("X-Rerank-Degraded = %q, want false", got)
		}
		if got := res.header.Get("X-Rerank-Reason"); got != "" {
			t.Fatalf("X-Rerank-Reason = %q, want it absent on a GPU ranking", got)
		}
	})

	t.Run("bm25 fallback", func(t *testing.T) {
		env := newTestEnv(t, map[string]string{"TEI_URL": failingTEI(t).URL})
		res := env.post(t, "/search", map[string]any{"query": "distributed search", "max_results": 3}, testKey)
		if res.status != http.StatusOK {
			t.Fatalf("status %d: %s", res.status, res.body)
		}
		if got := res.header.Get("X-Rerank-Engine"); got != "bm25" {
			t.Fatalf("X-Rerank-Engine = %q, want bm25", got)
		}
		if got := res.header.Get("X-Rerank-Degraded"); got != "true" {
			t.Fatalf("X-Rerank-Degraded = %q, want true", got)
		}
		if got := res.header.Get("X-Rerank-Reason"); got != "tei_unavailable" {
			t.Fatalf("X-Rerank-Reason = %q, want tei_unavailable", got)
		}
		// The degraded response is still a complete answer, not an error.
		if out := decodeSearch(t, res); len(out.Results) == 0 {
			t.Fatal("a fallback search must still return results")
		}
	})

	t.Run("fast depth is lexical by design", func(t *testing.T) {
		env := newTestEnv(t, nil)
		res := env.post(t, "/search", map[string]any{"query": "distributed search", "search_depth": "fast", "max_results": 2}, testKey)
		if res.status != http.StatusOK {
			t.Fatalf("status %d: %s", res.status, res.body)
		}
		if got := res.header.Get("X-Rerank-Engine"); got != "bm25" {
			t.Fatalf("X-Rerank-Engine = %q, want bm25", got)
		}
		if got := res.header.Get("X-Rerank-Reason"); got != "fast_depth" {
			t.Fatalf("X-Rerank-Reason = %q, want fast_depth", got)
		}
	})

	t.Run("ultra fast ranks nothing", func(t *testing.T) {
		env := newTestEnv(t, nil)
		res := env.post(t, "/search", map[string]any{"query": "distributed search", "search_depth": "ultra-fast", "max_results": 2}, testKey)
		if res.status != http.StatusOK {
			t.Fatalf("status %d: %s", res.status, res.body)
		}
		if got := res.header.Get("X-Rerank-Engine"); got != "none" {
			t.Fatalf("X-Rerank-Engine = %q, want none", got)
		}
		if got := res.header.Get("X-Rerank-Degraded"); got != "false" {
			t.Fatalf("X-Rerank-Degraded = %q, want false: nothing was reranked on request", got)
		}
	})

	t.Run("index only", func(t *testing.T) {
		env := newTestEnv(t, nil)
		res := env.post(t, "/search", map[string]any{"query": "distributed search", "index_only": true}, testKey)
		if res.status != http.StatusOK {
			t.Fatalf("status %d: %s", res.status, res.body)
		}
		if got := res.header.Get("X-Rerank-Engine"); got != "none" {
			t.Fatalf("X-Rerank-Engine = %q, want none", got)
		}
	})

	t.Run("exa facade reports the same engine", func(t *testing.T) {
		env := newTestEnv(t, nil)
		res := env.post(t, "/exa/search", map[string]any{"query": "distributed search", "numResults": 3}, testKey)
		if res.status != http.StatusOK {
			t.Fatalf("status %d: %s", res.status, res.body)
		}
		if got := res.header.Get("X-Rerank-Engine"); got != "tei" {
			t.Fatalf("X-Rerank-Engine = %q, want tei", got)
		}
		if got := res.header.Get("X-Rerank-Degraded"); got != "false" {
			t.Fatalf("X-Rerank-Degraded = %q, want false", got)
		}
	})

	t.Run("exa facade reports the fallback", func(t *testing.T) {
		env := newTestEnv(t, map[string]string{"TEI_URL": failingTEI(t).URL})
		res := env.post(t, "/exa/search", map[string]any{"query": "distributed search", "numResults": 2}, testKey)
		if res.status != http.StatusOK {
			t.Fatalf("status %d: %s", res.status, res.body)
		}
		if got := res.header.Get("X-Rerank-Engine"); got != "bm25" {
			t.Fatalf("X-Rerank-Engine = %q, want bm25", got)
		}
		if got := res.header.Get("X-Rerank-Reason"); got != "tei_unavailable" {
			t.Fatalf("X-Rerank-Reason = %q, want tei_unavailable", got)
		}
	})
}

// TestSearchRerankHeaderSurvivesCacheHit pins the provenance to the payload: a
// cached response is ranked by whatever produced it, and the header must keep
// saying so instead of flipping to "none" because no scorer ran this time.
func TestSearchRerankHeaderSurvivesCacheHit(t *testing.T) {
	env := newTestEnv(t, nil)
	payload := map[string]any{"query": "cached provenance", "max_results": 3}
	first := env.post(t, "/search", payload, testKey)
	if first.status != http.StatusOK {
		t.Fatalf("status %d: %s", first.status, first.body)
	}
	second := env.post(t, "/search", payload, testKey)
	if second.status != http.StatusOK {
		t.Fatalf("status %d: %s", second.status, second.body)
	}
	if !strings.Contains(second.header.Get("X-Timing"), "cache=") {
		t.Fatalf("second response was not a cache hit: %s", second.header.Get("X-Timing"))
	}
	if got := second.header.Get("X-Rerank-Engine"); got != "tei" {
		t.Fatalf("cached X-Rerank-Engine = %q, want tei", got)
	}
	if got := second.header.Get("X-Rerank-Degraded"); got != "false" {
		t.Fatalf("cached X-Rerank-Degraded = %q, want false", got)
	}
}

func TestSearchDebugRankingRequiresAdmin(t *testing.T) {
	env := newTestEnv(t, map[string]string{"ADMIN_KEY": adminKey})
	body := map[string]any{"query": "distributed search", "max_results": 3, "debug_ranking": true}

	// No credential at all: the usual 401, not a hint about the parameter.
	if res := env.post(t, "/search", body, ""); res.status != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d, want 401 (%s)", res.status, res.body)
	}
	// A customer key is a real key, but not the administrative one.
	if res := env.post(t, "/search", body, testKey); res.status != http.StatusForbidden {
		t.Fatalf("customer-key status = %d, want 403 (%s)", res.status, res.body)
	}
	// Without ADMIN_KEY configured the flag can never be satisfied.
	noAdmin := newTestEnv(t, nil)
	if res := noAdmin.post(t, "/search", body, testKey); res.status != http.StatusForbidden {
		t.Fatalf("status without ADMIN_KEY = %d, want 403 (%s)", res.status, res.body)
	}
	// The admin credential is still rejected on /search when it does not ask for
	// the debug comparison.
	plain := map[string]any{"query": "distributed search", "max_results": 3}
	if res := env.post(t, "/search", plain, adminKey); res.status != http.StatusUnauthorized {
		t.Fatalf("admin key on a normal search = %d, want 401 (%s)", res.status, res.body)
	}
}

func TestSearchDebugRankingComparesSameCandidates(t *testing.T) {
	gpu, calls := gpuTEI(t)
	env := newTestEnv(t, map[string]string{"TEI_URL": gpu.URL, "ADMIN_KEY": adminKey})

	// Baseline: how much GPU a normal search of this shape costs.
	base := calls.Load()
	normal := env.post(t, "/search", map[string]any{"query": "distributed search", "max_results": 3}, testKey)
	if normal.status != http.StatusOK {
		t.Fatalf("baseline status %d: %s", normal.status, normal.body)
	}
	normalCalls := calls.Load() - base
	if normalCalls < 1 {
		t.Fatalf("baseline made %d GPU calls, expected at least one", normalCalls)
	}

	res := env.post(t, "/search", map[string]any{
		"query": "distributed search", "max_results": 3, "debug_ranking": true,
	}, adminKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	// Exactly one extra GPU pass: the comparison re-scores the captured set once
	// and does nothing else.
	debugCalls := calls.Load() - base - normalCalls
	if debugCalls != normalCalls+1 {
		t.Fatalf("debug request made %d GPU calls, normal request %d: want exactly one more", debugCalls, normalCalls)
	}

	out := decodeSearch(t, res)
	if out.RankingCompare == nil {
		t.Fatal("ranking_compare missing from a debug_ranking response")
	}
	cmp := out.RankingCompare
	if cmp.Reason != "" {
		t.Fatalf("reason = %q, want empty when the GPU leg ran", cmp.Reason)
	}
	if len(cmp.GPUTop3) != 3 || len(cmp.BM25Top3) != 3 {
		t.Fatalf("gpu=%d bm25=%d, want 3 each", len(cmp.GPUTop3), len(cmp.BM25Top3))
	}
	if cmp.Overlap != 3 {
		t.Fatalf("overlap = %d, want 3: both legs scored the same three pages", cmp.Overlap)
	}
	// Both legs scored the same captured set, so the two lists describe the same
	// documents; the fake GPU prefers the higher page number, BM25 is tied and
	// keeps candidate order.
	gpuURLs := map[string]struct{}{}
	for i, hit := range cmp.GPUTop3 {
		if i > 0 && cmp.GPUTop3[i-1].Score <= hit.Score {
			t.Fatalf("gpu_top3 is not ordered by score: %v", cmp.GPUTop3)
		}
		gpuURLs[hit.URL] = struct{}{}
	}
	for _, hit := range cmp.BM25Top3 {
		if hit.Score <= 0 {
			t.Fatalf("bm25_top3 has a non-positive score: %v", cmp.BM25Top3)
		}
		if _, ok := gpuURLs[hit.URL]; !ok {
			t.Fatalf("bm25_top3 contains %s, which the GPU leg never saw: %v vs %v", hit.URL, cmp.BM25Top3, cmp.GPUTop3)
		}
	}
	if cmp.GPUTop3[0].Score <= cmp.BM25Top3[0].Score {
		t.Fatalf("gpu top score %.4f should beat the tied BM25 score %.4f", cmp.GPUTop3[0].Score, cmp.BM25Top3[0].Score)
	}
	// The comparison describes the ranking this response actually serves: the
	// GPU ordering is the returned order, unchanged by the diagnostic pass.
	if len(out.Results) != len(cmp.GPUTop3) {
		t.Fatalf("results = %d, gpu_top3 = %d", len(out.Results), len(cmp.GPUTop3))
	}
	for i, hit := range cmp.GPUTop3 {
		if out.Results[i].URL != hit.URL {
			t.Fatalf("position %d: results say %s, gpu_top3 says %s", i, out.Results[i].URL, hit.URL)
		}
	}

	// A normal replay of the same query is a cache hit: no GPU at all, and no
	// comparison in the body it was never asked for.
	before := calls.Load()
	hit := env.post(t, "/search", map[string]any{"query": "distributed search", "max_results": 3}, testKey)
	if hit.status != http.StatusOK {
		t.Fatalf("cache hit status %d: %s", hit.status, hit.body)
	}
	if !strings.Contains(hit.header.Get("X-Timing"), "cache=") {
		t.Fatalf("expected a cache hit: %s", hit.header.Get("X-Timing"))
	}
	if got := calls.Load() - before; got != 0 {
		t.Fatalf("a cache hit made %d GPU calls, want 0", got)
	}
	if strings.Contains(string(hit.body), "ranking_compare") {
		t.Fatalf("ranking_compare leaked into a normal response: %s", hit.body)
	}
	control := decodeSearch(t, hit)
	if len(control.Results) != len(out.Results) {
		t.Fatalf("debug results = %d, control results = %d", len(out.Results), len(control.Results))
	}
	for i := range control.Results {
		if control.Results[i].URL != out.Results[i].URL {
			t.Fatalf("result order changed by debug_ranking: position %d is %s, want %s",
				i, out.Results[i].URL, control.Results[i].URL)
		}
	}
}

// TestSearchDebugRankingSharesCandidateSetWithNormalOrder runs the same query
// with and without the flag and requires the identical ranked order, which is the
// "no behaviour change" half of the contract.
func TestSearchDebugRankingSharesCandidateSetWithNormalOrder(t *testing.T) {
	gpu, _ := gpuTEI(t)
	env := newTestEnv(t, map[string]string{"TEI_URL": gpu.URL, "ADMIN_KEY": adminKey})

	debug := env.post(t, "/search", map[string]any{
		"query": "distributed search", "max_results": 3, "debug_ranking": true,
	}, adminKey)
	if debug.status != http.StatusOK {
		t.Fatalf("debug status %d: %s", debug.status, debug.body)
	}
	// The debug request bypasses the cache in both directions, so this control is
	// a genuine second run of the pipeline rather than a replay of the debug
	// payload. The fake GPU scores by page content, so both runs must agree.
	control := env.post(t, "/search", map[string]any{
		"query": "distributed search", "max_results": 3,
	}, testKey)
	if control.status != http.StatusOK {
		t.Fatalf("control status %d: %s", control.status, control.body)
	}
	a, b := decodeSearch(t, debug), decodeSearch(t, control)
	if len(a.Results) != len(b.Results) || len(a.Results) == 0 {
		t.Fatalf("debug %d results, control %d", len(a.Results), len(b.Results))
	}
	for i := range a.Results {
		if a.Results[i].URL != b.Results[i].URL {
			t.Fatalf("position %d: debug %s, control %s", i, a.Results[i].URL, b.Results[i].URL)
		}
	}
}

func TestSearchDebugRankingReportsUnavailableGPU(t *testing.T) {
	env := newTestEnv(t, map[string]string{"TEI_URL": failingTEI(t).URL, "ADMIN_KEY": adminKey})
	res := env.post(t, "/search", map[string]any{
		"query": "distributed search", "max_results": 3, "debug_ranking": true,
	}, adminKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	out := decodeSearch(t, res)
	if out.RankingCompare == nil {
		t.Fatal("ranking_compare missing when the GPU leg fails")
	}
	cmp := out.RankingCompare
	if cmp.Reason != "tei_unavailable" {
		t.Fatalf("reason = %q, want tei_unavailable", cmp.Reason)
	}
	if cmp.GPUTop3 == nil || len(cmp.GPUTop3) != 0 {
		t.Fatalf("gpu_top3 = %v, want an empty array", cmp.GPUTop3)
	}
	if len(cmp.BM25Top3) == 0 {
		t.Fatal("bm25_top3 must still be reported when the GPU leg is unavailable")
	}
	if cmp.Overlap != 0 {
		t.Fatalf("overlap = %d, want 0 with no GPU list", cmp.Overlap)
	}
	// The response itself is still the BM25 ranking, and says so.
	if got := res.header.Get("X-Rerank-Engine"); got != "bm25" {
		t.Fatalf("X-Rerank-Engine = %q, want bm25", got)
	}
}

func TestSearchDebugRankingValidation(t *testing.T) {
	env := newTestEnv(t, map[string]string{"ADMIN_KEY": adminKey})
	cases := []map[string]any{
		{"query": "x", "debug_ranking": true, "search_depth": "snapshot", "snapshot_id": today()},
		{"query": "x", "debug_ranking": true, "index_only": true},
	}
	for _, body := range cases {
		res := env.post(t, "/search", body, adminKey)
		if res.status != http.StatusBadRequest {
			t.Fatalf("body %v: status = %d, want 400 (%s)", body, res.status, res.body)
		}
	}
}

// TestSearchStreamReportsRerank covers the transport that cannot carry headers:
// the status line is written before the ranking runs, so the same provenance is
// reported in the done event instead.
func TestSearchStreamReportsRerank(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/search", streamBody("distributed search", nil), testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	events := parseSSE(t, string(res.body))
	done := events[len(events)-1]
	if done.name != "done" {
		t.Fatalf("last event = %q, want done", done.name)
	}
	rerank, _ := done.data["rerank"].(map[string]any)
	if rerank == nil {
		t.Fatal("done event has no rerank provenance")
	}
	if rerank["engine"] != "tei" || rerank["degraded"] != false {
		t.Fatalf("done rerank = %v, want tei/not degraded", rerank)
	}
	if res.header.Get("X-Rerank-Engine") != "" {
		t.Fatal("a stream cannot carry ranking headers; they must not be set after the status line")
	}
}

// TestSearchStreamDebugRankingIncludesComparison keeps both transports on the
// same schema: a streaming debug search carries ranking_compare in the done
// response.
func TestSearchStreamDebugRankingIncludesComparison(t *testing.T) {
	env := newTestEnv(t, map[string]string{"ADMIN_KEY": adminKey})
	res := env.post(t, "/search", streamBody("distributed search", map[string]any{"debug_ranking": true}), adminKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	events := parseSSE(t, string(res.body))
	done := events[len(events)-1]
	response, _ := done.data["response"].(map[string]any)
	if response == nil {
		t.Fatalf("done event has no response: %v", done.data)
	}
	compare, _ := response["ranking_compare"].(map[string]any)
	if compare == nil {
		t.Fatal("streamed debug response has no ranking_compare")
	}
	if list, _ := compare["bm25_top3"].([]any); len(list) == 0 {
		t.Fatalf("bm25_top3 = %v, want entries", compare["bm25_top3"])
	}
}

func TestTopRankedDedupesURLs(t *testing.T) {
	scores := []float64{0.1, 0.9, 0.5, 0.2, 0.8}
	urls := []string{"a", "a", "b", "c", "b"}
	got := topRanked(scores, urls, 3)
	if len(got) != 3 {
		t.Fatalf("got %d entries, want 3: %v", len(got), got)
	}
	// Highest score first, one entry per URL: a's best is 0.9 (candidate 1),
	// b's is 0.8 (candidate 4), c is 0.2.
	want := []string{"a", "b", "c"}
	for i, w := range want {
		if got[i].URL != w {
			t.Fatalf("top3 = %v, want %v", got, want)
		}
	}
	if len(topRanked(nil, nil, 3)) != 0 {
		t.Fatal("empty input must produce an empty list, not nil-with-entries")
	}
	if len(topRanked([]float64{0.5}, []string{""}, 3)) != 0 {
		t.Fatal("candidates without a URL must be skipped")
	}
}

func TestRankedOverlap(t *testing.T) {
	a := []RankingCandidate{{URL: "x"}, {URL: "y"}, {URL: "z"}}
	b := []RankingCandidate{{URL: "z"}, {URL: "y"}, {URL: "w"}}
	if got := rankedOverlap(a, b); got != 2 {
		t.Fatalf("overlap = %d, want 2", got)
	}
	if got := rankedOverlap(a, nil); got != 0 {
		t.Fatalf("overlap with nothing = %d, want 0", got)
	}
}
