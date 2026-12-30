package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/embed"
	"github.com/astralabs/tavilyd/internal/vector"
)

// fakeEmbeddings is an OpenAI-compatible /v1/embeddings endpoint with a
// deterministic bag-of-words model. It exists to prove the HTTP path end to end:
// how many requests the semantic layer sends, how it batches them, and what it
// does when the endpoint changes its vector width underneath it.
type fakeEmbeddings struct {
	mu      sync.Mutex
	calls   int
	batches []int
	models  []string
	// dim is the response width; 0 means 32.
	dim int
	// widths overrides dim per call, shifted as calls arrive.
	widths []int
	// delay holds the response, to exercise timeouts.
	delay time.Duration
	// status, when set, fails the request.
	status int
}

func (f *fakeEmbeddings) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.calls++
		f.batches = append(f.batches, len(req.Input))
		f.models = append(f.models, req.Model)
		dim := f.dim
		if dim == 0 {
			dim = 32
		}
		if len(f.widths) > 0 {
			dim = f.widths[0]
			f.widths = f.widths[1:]
		}
		delay, status := f.delay, f.status
		f.mu.Unlock()

		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"message":"embeddings exploded"}}`))
			return
		}
		data := make([]map[string]any, len(req.Input))
		for i, text := range req.Input {
			data[i] = map[string]any{"index": i, "embedding": bagOfWordsVector(text, dim)}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	return mux
}

// setDim changes the width every later response uses, which is what a model swap
// behind the same endpoint looks like.
func (f *fakeEmbeddings) setDim(dim int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dim = dim
}

func (f *fakeEmbeddings) snap() (int, []int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, append([]int(nil), f.batches...), append([]string(nil), f.models...)
}

// bagOfWordsVector hashes the words of text into dim buckets. Any two pages that
// share vocabulary get a positive cosine - which is all a test needs from a
// stand-in embedder.
func bagOfWordsVector(text string, dim int) []float32 {
	vec := make([]float32, dim)
	for _, word := range strings.Fields(strings.ToLower(text)) {
		h := fnv.New64a()
		_, _ = h.Write([]byte(word))
		vec[int(h.Sum64()%uint64(dim))]++
	}
	return vec
}

// newHTTPEmbedderFixture wires an httptest embeddings endpoint to the HTTP
// embedder under test.
func newHTTPEmbedderFixture(t *testing.T, fake *fakeEmbeddings) (embed.Embedder, *fakeEmbeddings) {
	t.Helper()
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return embed.NewHTTPEmbedder(srv.URL, "fake-embed-32", "sk-test"), fake
}

func newHTTPTestIndex(t *testing.T, emb embed.Embedder, st vector.Store) *semanticIndex {
	t.Helper()
	idx := newSemanticIndex(testSemanticConfig(), emb, st, testLogger())
	if idx == nil {
		t.Fatal("semantic index not built")
	}
	return idx
}

func TestSemanticHTTPEmbedderEndToEnd(t *testing.T) {
	emb, fake := newHTTPEmbedderFixture(t, &fakeEmbeddings{})
	store := vector.NewMemoryStore(vector.Config{MaxDocs: 10, TTL: time.Hour})
	idx := newHTTPTestIndex(t, emb, store)
	ctx := context.Background()

	idx.Index(ctx, "https://example.test/hybrid", "Hybrid retrieval",
		"hybrid retrieval merges vector search and lexical search candidate sets before reranking")
	idx.Index(ctx, "https://example.test/bread", "Sourdough",
		"a sourdough starter needs flour, water and a warm kitchen")

	calls, batches, models := fake.snap()
	if calls != 2 {
		t.Fatalf("embeddings requests = %d, want one per page", calls)
	}
	for _, n := range batches {
		if n != 1 {
			t.Fatalf("batch sizes = %v, want one input per indexed page", batches)
		}
	}
	if len(models) == 0 || models[0] != "fake-embed-32" {
		t.Fatalf("model not sent to the endpoint: %v", models)
	}
	if store.Len() != 2 {
		t.Fatalf("store Len() = %d, want 2", store.Len())
	}

	// The vectors the endpoint returned are the ones in the index: a query
	// answered through the same embedder must find the page.
	hits, indexed, err := idx.SimilarToURL(ctx, "https://example.test/hybrid", 5)
	if err != nil || !indexed {
		t.Fatalf("SimilarToURL = %v, indexed=%v", err, indexed)
	}
	if len(hits) == 0 {
		t.Fatal("no neighbour for an indexed page")
	}
	queryHits, err := idx.SimilarToQuery(ctx, "sourdough starter flour water", 5)
	if err != nil {
		t.Fatalf("SimilarToQuery: %v", err)
	}
	if len(queryHits) == 0 || queryHits[0].ID != "url:https://example.test/bread" {
		t.Fatalf("query search returned %+v, want the sourdough page first", queryHits)
	}

	// Similarity embeds the query and the candidates in one call, and every
	// score is a cosine in [-1, 1].
	scores, err := idx.Similarity(ctx, "vector retrieval", []string{
		"hybrid retrieval merges vector search and lexical search",
		"a sourdough starter needs flour and water",
	})
	if err != nil {
		t.Fatalf("Similarity: %v", err)
	}
	if len(scores) != 2 {
		t.Fatalf("scores = %v", scores)
	}
	for _, s := range scores {
		if s < -1 || s > 1 {
			t.Fatalf("cosine out of range: %v", scores)
		}
	}
}

func TestSemanticHTTPEmbedderBatchesInputs(t *testing.T) {
	emb, fake := newHTTPEmbedderFixture(t, &fakeEmbeddings{})
	idx := newHTTPTestIndex(t, emb, vector.NewMemoryStore(vector.Config{MaxDocs: 10, TTL: time.Hour}))

	// 40 candidates plus the query is 41 inputs; the HTTP embedder sends at most
	// 32 per request, so this has to be two round trips, not 41.
	texts := make([]string, 40)
	for i := range texts {
		texts[i] = fmt.Sprintf("candidate page number %d about vector retrieval", i)
	}
	scores, err := idx.Similarity(context.Background(), "vector retrieval", texts)
	if err != nil {
		t.Fatalf("Similarity: %v", err)
	}
	if len(scores) != len(texts) {
		t.Fatalf("scores = %d, want %d", len(scores), len(texts))
	}
	calls, batches, _ := fake.snap()
	if calls != 2 {
		t.Fatalf("requests = %d, want 2 batches for 41 inputs: %v", calls, batches)
	}
	total := 0
	for _, n := range batches {
		if n > 32 {
			t.Fatalf("batch of %d inputs exceeds the 32-input cap: %v", n, batches)
		}
		total += n
	}
	if total != len(texts)+1 {
		t.Fatalf("inputs sent = %d, want %d", total, len(texts)+1)
	}
}

func TestSemanticHTTPEmbedderRejectsDimensionChange(t *testing.T) {
	// The first response defines the width; every later one disagrees with it.
	emb, fake := newHTTPEmbedderFixture(t, &fakeEmbeddings{widths: []int{8}})
	store := vector.NewMemoryStore(vector.Config{MaxDocs: 10, TTL: time.Hour})
	idx := newHTTPTestIndex(t, emb, store)
	ctx := context.Background()

	idx.Index(ctx, "https://example.test/first", "First", "the first page defines an eight dimension space")
	if store.Len() != 1 {
		t.Fatalf("store Len() = %d after the first page, want 1", store.Len())
	}
	fake.setDim(4)
	// The second page comes back at four dimensions: it must not be stored next
	// to an incompatible neighbour.
	idx.Index(ctx, "https://example.test/second", "Second", "the second page disagrees about the width")
	if store.Len() != 1 {
		t.Fatalf("store Len() = %d, want 1: a mismatched vector was stored", store.Len())
	}

	_, err := idx.Similarity(ctx, "anything", []string{"a candidate"})
	if err == nil {
		t.Fatal("Similarity accepted a vector width change")
	}
	// The message has to name both widths and the knob, or an operator has a
	// silent ranking regression instead of a log line to act on.
	for _, want := range []string{"4-dimension", "8", "EMBEDDINGS_MODEL"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
	if _, err := idx.SimilarToQuery(ctx, "anything", 3); err == nil {
		t.Fatal("SimilarToQuery accepted a vector width change")
	}
}

func TestSemanticHTTPEmbedderEmbedCache(t *testing.T) {
	emb, fake := newHTTPEmbedderFixture(t, &fakeEmbeddings{})
	store := vector.NewMemoryStore(vector.Config{MaxDocs: 20, TTL: time.Hour})
	idx := newHTTPTestIndex(t, emb, store)
	ctx := context.Background()

	body := "the same syndicated article about hybrid retrieval, republished under two hosts"
	idx.Index(ctx, "https://a.test/article", "Hybrid retrieval", body)
	idx.Index(ctx, "https://b.test/article", "Hybrid retrieval", body)
	if calls, _, _ := fake.snap(); calls != 1 {
		t.Fatalf("identical text under two URLs cost %d requests, want 1", calls)
	}
	if store.Len() != 2 {
		t.Fatalf("store Len() = %d, want both pages indexed", store.Len())
	}

	// A repeated query is served from the cache too.
	if _, err := idx.SimilarToQuery(ctx, "a repeated query about retrieval", 3); err != nil {
		t.Fatal(err)
	}
	afterFirstQuery, _, _ := fake.snap()
	if _, err := idx.SimilarToQuery(ctx, "a repeated query about retrieval", 3); err != nil {
		t.Fatal(err)
	}
	if calls, _, _ := fake.snap(); calls != afterFirstQuery {
		t.Fatalf("the same query was embedded twice: %d requests, want %d", calls, afterFirstQuery)
	}

	// The cache is TTL-scoped like the index: once the page's window closes, the
	// page is embedded again rather than served a vector that may be stale.
	now := time.Now()
	idx.now = func() time.Time { return now.Add(2 * time.Hour) }
	idx.Index(ctx, "https://a.test/article", "Hybrid retrieval", body)
	if calls, _, _ := fake.snap(); calls != afterFirstQuery+1 {
		t.Fatalf("requests = %d after the TTL, want %d", calls, afterFirstQuery+1)
	}
}

func TestSemanticHTTPEmbedderTimeoutDropsThePage(t *testing.T) {
	emb, _ := newHTTPEmbedderFixture(t, &fakeEmbeddings{delay: 2 * time.Second})
	store := vector.NewMemoryStore(vector.Config{MaxDocs: 10, TTL: time.Hour})
	idx := newHTTPTestIndex(t, emb, store)

	// Index inherits the caller's deadline (a page fetch that is already over
	// must not wait for the embeddings endpoint) and its own 3 s ceiling.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	idx.Index(ctx, "https://example.test/slow", "Slow", "a page whose embedding endpoint never answers in time")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Index waited %s on a cancelled embed", elapsed)
	}
	if store.Len() != 0 {
		t.Fatalf("store Len() = %d after a timed-out embed", store.Len())
	}
}

func TestSemanticHTTPEmbedderFailureUnreachableEndpoint(t *testing.T) {
	srv := httptest.NewServer((&fakeEmbeddings{status: http.StatusBadGateway}).handler())
	defer srv.Close()
	emb := embed.NewHTTPEmbedder(srv.URL, "fake", "")
	store := vector.NewMemoryStore(vector.Config{MaxDocs: 10, TTL: time.Hour})
	idx := newHTTPTestIndex(t, emb, store)

	idx.Index(context.Background(), "https://example.test/x", "X", "a page the endpoint cannot embed")
	if store.Len() != 0 {
		t.Fatalf("store Len() = %d after a failed embed", store.Len())
	}
	if _, err := idx.Similarity(context.Background(), "q", []string{"a"}); err == nil {
		t.Fatal("Similarity hid a failing embeddings endpoint")
	}
}

// testClock drives the TTL assertions without sleeping.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestEmbedCacheBoundAndTTL(t *testing.T) {
	clk := &testClock{t: time.Unix(1700000000, 0)}
	cache := newEmbedCache(2, time.Minute, clk.now)
	key := func(s string) [sha256.Size]byte { return sha256.Sum256([]byte(s)) }

	cache.put(key("a"), []float32{1, 0})
	clk.advance(time.Second)
	cache.put(key("b"), []float32{0, 1})
	clk.advance(time.Second)
	cache.put(key("c"), []float32{1, 1})

	if got := cache.size(); got != 2 {
		t.Fatalf("cache size = %d, want the bound 2", got)
	}
	if _, ok := cache.get(key("a")); ok {
		t.Fatal("the oldest entry survived the bound")
	}
	if _, ok := cache.get(key("c")); !ok {
		t.Fatal("the newest entry was evicted")
	}

	// The returned vector is a copy: normalizing what Get hands out must not
	// rewrite the cached value.
	vec, ok := cache.get(key("c"))
	if !ok {
		t.Fatal("cache lost a live entry")
	}
	vec[0] = 42
	if again, _ := cache.get(key("c")); again[0] == 42 {
		t.Fatal("cache returned an aliased vector")
	}

	clk.advance(2 * time.Minute)
	for _, k := range []string{"b", "c"} {
		if _, ok := cache.get(key(k)); ok {
			t.Fatalf("cache served %q past its TTL", k)
		}
	}
	if got := cache.size(); got != 0 {
		t.Fatalf("cache size = %d after expiry, want 0", got)
	}
}
