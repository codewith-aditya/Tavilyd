package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/embed"
	"github.com/astralabs/tavilyd/internal/search"
	"github.com/astralabs/tavilyd/internal/vector"
)

// countingEmbedder records how often it was called, so the "do not re-embed the
// same page within the TTL" promise is testable.
type countingEmbedder struct {
	inner embed.Embedder

	mu    sync.Mutex
	calls int
	texts []string
	err   error
}

func (c *countingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	c.mu.Lock()
	c.calls++
	c.texts = append(c.texts, texts...)
	err := c.err
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return c.inner.Embed(ctx, texts)
}

func (c *countingEmbedder) Dim() int     { return c.inner.Dim() }
func (c *countingEmbedder) Name() string { return "counting:" + c.inner.Name() }

func (c *countingEmbedder) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func testSemanticConfig() *config.Config {
	return &config.Config{
		SemanticEnabled:  true,
		SemanticWeight:   0.35,
		SemanticIndexTTL: time.Hour,
		SemanticMaxDocs:  100,
	}
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestSemanticIndexCachesByURL(t *testing.T) {
	emb := &countingEmbedder{inner: embed.NewHashEmbedder()}
	idx := newSemanticIndex(testSemanticConfig(), emb, vector.NewMemoryStore(vector.Config{MaxDocs: 10, TTL: time.Minute}), testLogger())
	ctx := context.Background()

	idx.Index(ctx, "https://example.test/post?utm_source=x", "Post", "some article body about retrieval")
	idx.Index(ctx, "https://example.test/post", "Post", "some article body about retrieval")
	if got := emb.callCount(); got != 1 {
		t.Fatalf("embedded %d times, want 1: the same canonical URL must be embedded once per TTL", got)
	}
	if idx.store.Len() != 1 {
		t.Fatalf("store Len() = %d, want 1", idx.store.Len())
	}

	// Past the TTL the page is embedded again, because a stale vector is worse
	// than a repeated call.
	now := time.Now()
	idx.now = func() time.Time { return now.Add(2 * time.Hour) }
	idx.Index(ctx, "https://example.test/post", "Post", "some article body about retrieval")
	if got := emb.callCount(); got != 2 {
		t.Fatalf("embedded %d times after TTL expiry, want 2", got)
	}
}

func TestSemanticIndexNeverFailsTheRequest(t *testing.T) {
	emb := &countingEmbedder{inner: embed.NewHashEmbedder(), err: errors.New("endpoint down")}
	idx := newSemanticIndex(testSemanticConfig(), emb, vector.NewMemoryStore(vector.Config{MaxDocs: 10, TTL: time.Minute}), testLogger())
	// No panic, no error, nothing stored: indexing is best effort.
	idx.Index(context.Background(), "https://example.test/post", "Post", "body")
	if idx.store.Len() != 0 {
		t.Fatalf("store Len() = %d after a failed embed", idx.store.Len())
	}
	// An unparseable URL is skipped the same way.
	idx.Index(context.Background(), "not a url", "Post", "body")
}

func TestSemanticIndexSkipsEmptyText(t *testing.T) {
	emb := &countingEmbedder{inner: embed.NewHashEmbedder()}
	idx := newSemanticIndex(testSemanticConfig(), emb, vector.NewMemoryStore(vector.Config{MaxDocs: 10, TTL: time.Minute}), testLogger())
	idx.Index(context.Background(), "https://example.test/empty", "Untitled", "   ")
	if emb.callCount() != 0 {
		t.Fatalf("empty page was embedded %d times", emb.callCount())
	}
}

func TestBlendScore(t *testing.T) {
	cases := []struct {
		name             string
		lex, sem, weight float64
		want             float64
	}{
		{"weight zero keeps lexical", 0.8, 0.1, 0, 0.8},
		{"weight one keeps semantic", 0.8, 0.1, 1, 0.1},
		{"half", 0.8, 0.2, 0.5, 0.5},
		{"configured default", 0.9, 0.5, 0.35, 0.76},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := blendScore(tc.lex, tc.sem, tc.weight); got < tc.want-1e-9 || got > tc.want+1e-9 {
				t.Fatalf("blendScore(%v, %v, %v) = %v, want %v", tc.lex, tc.sem, tc.weight, got, tc.want)
			}
		})
	}
}

type exaFindSimilarBody struct {
	RequestID string `json:"requestId"`
	Results   []struct {
		ID    string  `json:"id"`
		URL   string  `json:"url"`
		Title string  `json:"title"`
		Score float64 `json:"score"`
	} `json:"results"`
}

func TestExaFindSimilarReturnsNeighboursInScoreOrder(t *testing.T) {
	env := newTestEnv(t, nil)
	if env.srv.semantic == nil {
		t.Fatal("semantic layer should be on by default")
	}
	// Seed with fixed vectors so the assertion is about the handler, not about
	// what the hash embedder thinks of the fixture text.
	seed := []struct {
		url string
		vec []float32
	}{
		{"https://example.test/seed", []float32{1, 0, 0}},
		{"https://example.test/close", []float32{0.9, 0.1, 0}},
		{"https://example.test/far", []float32{0.2, 0.8, 0}},
	}
	for _, s := range seed {
		id, _ := semanticDocID(s.url)
		if err := env.srv.semantic.store.Put(context.Background(), id, s.vec,
			map[string]string{"url": s.url, "title": strings.ToUpper(strings.TrimPrefix(s.url, "https://example.test/"))}); err != nil {
			t.Fatal(err)
		}
	}

	res := env.post(t, "/exa/findSimilar", map[string]any{"url": "https://example.test/seed", "numResults": 5}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	var out exaFindSimilarBody
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, res.body)
	}
	if out.RequestID == "" {
		t.Fatal("missing requestId")
	}
	if len(out.Results) != 2 {
		t.Fatalf("results = %d, want the two neighbours (the seed must not be its own neighbour): %s", len(out.Results), res.body)
	}
	if out.Results[0].URL != "https://example.test/close" {
		t.Fatalf("first result = %q, want the closest neighbour", out.Results[0].URL)
	}
	if out.Results[0].Score <= out.Results[1].Score {
		t.Fatalf("results not in score order: %v", out.Results)
	}
	for _, r := range out.Results {
		if r.ID != r.URL {
			t.Fatalf("id %q != url %q", r.ID, r.URL)
		}
		if r.Title == "" {
			t.Fatalf("title lost in transit: %+v", r)
		}
		if r.Score <= 0 {
			t.Fatalf("non-positive score returned: %+v", r)
		}
	}

	// numResults is a hard cap.
	res = env.post(t, "/exa/findSimilar", map[string]any{"url": "https://example.test/seed", "numResults": 1}, testKey)
	var one exaFindSimilarBody
	if err := json.Unmarshal(res.body, &one); err != nil {
		t.Fatal(err)
	}
	if len(one.Results) != 1 {
		t.Fatalf("numResults=1 returned %d results", len(one.Results))
	}
}

func TestExaFindSimilarRoundTripThroughIndex(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	// Real embeddings from the configured (offline) embedder: pages about the
	// same topic must come back, an unrelated page must not outrank them.
	env.srv.semantic.Index(ctx, "https://example.test/hybrid", "Hybrid retrieval",
		"hybrid retrieval merges vector search and lexical search candidate sets before reranking")
	env.srv.semantic.Index(ctx, "https://example.test/vector", "Vector search",
		"vector search returns nearest neighbours from an embedding index built for retrieval")
	env.srv.semantic.Index(ctx, "https://example.test/bread", "Sourdough",
		"a sourdough starter needs flour, water and a warm kitchen")

	res := env.post(t, "/exa/findSimilar", map[string]any{"url": "https://example.test/hybrid"}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	var out exaFindSimilarBody
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) == 0 {
		t.Fatalf("no neighbours: %s", res.body)
	}
	if out.Results[0].URL != "https://example.test/vector" {
		t.Fatalf("top neighbour = %q, want the vector-search page", out.Results[0].URL)
	}
	for i := 1; i < len(out.Results); i++ {
		if out.Results[i-1].Score < out.Results[i].Score {
			t.Fatalf("results not in score order: %+v", out.Results)
		}
	}
}

func TestExaFindSimilarUnindexedURL(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/exa/findSimilar", map[string]any{"url": "https://never-fetched.test/page"}, testKey)
	if res.status != http.StatusNotFound {
		t.Fatalf("status %d, want 404: %s", res.status, res.body)
	}
	if !strings.Contains(string(res.body), "url not indexed yet; call /exa/contents first") {
		t.Fatalf("404 body does not explain the remedy: %s", res.body)
	}
	if strings.Contains(string(res.body), "never-fetched.test/page") && strings.Contains(string(res.body), "\"results\"") {
		t.Fatalf("an unindexed url must not produce results: %s", res.body)
	}
}

func TestExaFindSimilarByQuery(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	env.srv.semantic.Index(ctx, "https://example.test/vector", "Vector search",
		"vector search returns nearest neighbours from an embedding index")
	env.srv.semantic.Index(ctx, "https://example.test/bread", "Sourdough",
		"a sourdough starter needs flour, water and a warm kitchen")

	res := env.post(t, "/exa/findSimilar", map[string]any{"query": "embedding index nearest neighbours"}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	var out exaFindSimilarBody
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) == 0 || out.Results[0].URL != "https://example.test/vector" {
		t.Fatalf("query lookup returned %+v", out.Results)
	}
}

func TestExaFindSimilarValidation(t *testing.T) {
	env := newTestEnv(t, nil)
	cases := []struct {
		name string
		body map[string]any
		key  string
		want int
	}{
		{"no url or query", map[string]any{}, testKey, http.StatusBadRequest},
		{"numResults zero", map[string]any{"url": "https://example.test/x", "numResults": 0}, testKey, http.StatusBadRequest},
		{"numResults too high", map[string]any{"url": "https://example.test/x", "numResults": 26}, testKey, http.StatusBadRequest},
		{"malformed url", map[string]any{"url": "not a url"}, testKey, http.StatusBadRequest},
		{"unauthenticated", map[string]any{"url": "https://example.test/x"}, "", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := env.post(t, "/exa/findSimilar", tc.body, tc.key)
			if res.status != tc.want {
				t.Fatalf("status %d, want %d: %s", res.status, tc.want, res.body)
			}
			var body struct {
				Detail struct {
					Error     string `json:"error"`
					RequestID string `json:"request_id"`
				} `json:"detail"`
			}
			if err := json.Unmarshal(res.body, &body); err != nil {
				t.Fatalf("decode: %v (%s)", err, res.body)
			}
			if body.Detail.Error == "" {
				t.Fatalf("error envelope missing: %s", res.body)
			}
		})
	}
}

func TestExaFindSimilarDisabled(t *testing.T) {
	env := newTestEnv(t, map[string]string{"SEMANTIC_ENABLED": "false"})
	if env.srv.semantic != nil {
		t.Fatal("semantic layer built while SEMANTIC_ENABLED=false")
	}
	res := env.post(t, "/exa/findSimilar", map[string]any{"query": "anything"}, testKey)
	if res.status != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503: %s", res.status, res.body)
	}
	if !strings.Contains(string(res.body), "SEMANTIC_ENABLED") {
		t.Fatalf("503 body does not name the switch: %s", res.body)
	}
}

func TestExaSearchNeuralBlend(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/exa/search", map[string]any{
		"query": "distributed search", "type": "neural", "numResults": 3,
	}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	var out struct {
		RequestID          string `json:"requestId"`
		ResolvedSearchType string `json:"resolvedSearchType"`
		Results            []struct {
			URL           string  `json:"url"`
			SemanticScore float64 `json:"semantic_score"`
		} `json:"results"`
		CostDollars map[string]any `json:"costDollars"`
	}
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, res.body)
	}
	if out.ResolvedSearchType != "neural" {
		t.Fatalf("resolvedSearchType = %q, want neural", out.ResolvedSearchType)
	}
	if len(out.Results) == 0 {
		t.Fatalf("no results: %s", res.body)
	}
	var sawScore bool
	for _, r := range out.Results {
		if r.SemanticScore > 0 {
			sawScore = true
		}
		if r.SemanticScore < 0 || r.SemanticScore > 1 {
			t.Fatalf("semantic_score out of range: %+v", r)
		}
	}
	if !sawScore {
		t.Fatalf("no result carried semantic_score: %s", res.body)
	}
	if out.RequestID == "" || out.CostDollars == nil {
		t.Fatalf("Exa envelope damaged: %s", res.body)
	}

	// The raw field must not appear as a zero value for keyword searches.
	kw := env.post(t, "/exa/search", map[string]any{"query": "distributed search", "type": "lite", "numResults": 2}, testKey)
	var keyword struct {
		ResolvedSearchType string           `json:"resolvedSearchType"`
		Results            []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(kw.body, &keyword); err != nil {
		t.Fatal(err)
	}
	if keyword.ResolvedSearchType != "keyword" {
		t.Fatalf("resolvedSearchType = %q, want keyword for type=lite", keyword.ResolvedSearchType)
	}
	for _, r := range keyword.Results {
		if _, exists := r["semantic_score"]; exists {
			t.Fatalf("semantic_score present on a keyword search: %v", r)
		}
	}
}

func TestExaSearchAutoAndDeepUseNeural(t *testing.T) {
	env := newTestEnv(t, nil)
	for _, typ := range []string{"auto", "deep", "NEURAL"} {
		res := env.post(t, "/exa/search", map[string]any{"query": "distributed search", "type": typ, "numResults": 2}, testKey)
		var out struct {
			ResolvedSearchType string `json:"resolvedSearchType"`
		}
		if err := json.Unmarshal(res.body, &out); err != nil {
			t.Fatalf("%s: decode: %v (%s)", typ, err, res.body)
		}
		if out.ResolvedSearchType != "neural" {
			t.Fatalf("type %q resolved to %q, want neural", typ, out.ResolvedSearchType)
		}
	}
}

func TestExtractIndexesFetchedPages(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/extract", map[string]any{"urls": env.htmlURL[0]}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	id, ok := semanticDocID(env.htmlURL[0])
	if !ok {
		t.Fatalf("test url is not canonicalizable: %s", env.htmlURL[0])
	}
	vec, meta, found := env.srv.semantic.store.Get(context.Background(), id)
	if !found {
		t.Fatalf("/extract did not index %s", env.htmlURL[0])
	}
	if len(vec) == 0 || meta["url"] == "" || meta["title"] == "" {
		t.Fatalf("indexed entry is incomplete: vec=%d meta=%v", len(vec), meta)
	}
}

func TestExaContentsIndexesFetchedPages(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/exa/contents", map[string]any{"ids": []string{env.htmlURL[1]}, "text": true}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	id, _ := semanticDocID(env.htmlURL[1])
	if _, _, found := env.srv.semantic.store.Get(context.Background(), id); !found {
		t.Fatalf("/exa/contents did not index %s", env.htmlURL[1])
	}
	// And the page is now a findSimilar target, which is the whole point.
	sim := env.post(t, "/exa/findSimilar", map[string]any{"url": env.htmlURL[1]}, testKey)
	if sim.status != http.StatusOK {
		t.Fatalf("findSimilar after contents: %d %s", sim.status, sim.body)
	}
}

func TestSemanticIndexKeyIsCanonical(t *testing.T) {
	canonical, err := search.Canonical("https://www.Example.test/post/?utm_source=x#top")
	if err != nil {
		t.Fatal(err)
	}
	id, ok := semanticDocID("https://www.Example.test/post/?utm_source=x#top")
	if !ok {
		t.Fatal("canonicalization failed")
	}
	if id != "url:"+canonical {
		t.Fatalf("id = %q, want url:%s", id, canonical)
	}
	if _, ok := semanticDocID("not a url"); ok {
		t.Fatal("unparseable url accepted")
	}
}
