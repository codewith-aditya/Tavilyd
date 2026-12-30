package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/astralabs/tavilyd/internal/embed"
	"github.com/astralabs/tavilyd/internal/vector"
)

// TestExaFindSimilarSurvivesRestartWithFileStore is the feature end to end: a
// page indexed while serving /extract is still a findSimilar target after the
// process (here: the store and the semantic index) is rebuilt on the same file.
func TestExaFindSimilarSurvivesRestartWithFileStore(t *testing.T) {
	env := newTestEnv(t, nil)
	cfg := env.srv.cfg
	path := filepath.Join(t.TempDir(), "semantic", "index.gob")

	// newStore builds the same store cmd/server builds for VECTOR_STORE=file.
	newStore := func() *vector.FileStore {
		t.Helper()
		store, err := vector.NewFileStore(vector.Options{
			Path:    path,
			MaxDocs: cfg.SemanticMaxDocs,
			TTL:     cfg.SemanticIndexTTL,
			Log:     testLogger(),
		})
		if err != nil {
			t.Fatalf("file store: %v", err)
		}
		return store
	}

	// The HTTP embedder is the configured production path; the hash embedder
	// would prove persistence just as well but not that a remote vector survives
	// the round trip through gob.
	emb, fake := newHTTPEmbedderFixture(t, &fakeEmbeddings{})
	first := newStore()
	env.srv.semantic = newSemanticIndex(cfg, emb, first, testLogger())

	res := env.post(t, "/extract", map[string]any{"urls": []string{env.htmlURL[0], env.htmlURL[1]}}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("extract status %d: %s", res.status, res.body)
	}
	if first.Len() != 2 {
		t.Fatalf("indexed %d pages, want 2: the extract did not reach the file store", first.Len())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("index file missing after indexing: %v", err)
	}
	if calls, _, _ := fake.snap(); calls == 0 {
		t.Fatal("the HTTP embedder was never called")
	}

	findSimilar := func() exaFindSimilarBody {
		t.Helper()
		res := env.post(t, "/exa/findSimilar", map[string]any{"url": env.htmlURL[0], "numResults": 5}, testKey)
		if res.status != http.StatusOK {
			t.Fatalf("findSimilar status %d: %s", res.status, res.body)
		}
		var out exaFindSimilarBody
		if err := json.Unmarshal(res.body, &out); err != nil {
			t.Fatalf("decode: %v (%s)", err, res.body)
		}
		return out
	}

	before := findSimilar()
	if len(before.Results) == 0 {
		t.Fatal("no neighbours while the page was still in memory")
	}
	if before.Results[0].URL != env.htmlURL[1] {
		t.Fatalf("neighbour = %q, want the second extracted page", before.Results[0].URL)
	}
	if before.Results[0].Title == "" {
		t.Fatalf("neighbour lost its title: %+v", before.Results[0])
	}

	// Restart: a brand-new store over the same file and a brand-new index, with
	// nothing else carried over. The URL lookup then needs no embeddings call at
	// all, because the seed vector came from disk.
	second := newStore()
	if second.Len() != 2 {
		t.Fatalf("reopened store Len() = %d, want 2", second.Len())
	}
	env.srv.semantic = newSemanticIndex(cfg, emb, second, testLogger())
	callsBefore, _, _ := fake.snap()
	after := findSimilar()
	if len(after.Results) != len(before.Results) {
		t.Fatalf("neighbours after restart = %d, want %d", len(after.Results), len(before.Results))
	}
	for i := range before.Results {
		if after.Results[i].URL != before.Results[i].URL {
			t.Fatalf("neighbour %d = %q after restart, want %q", i, after.Results[i].URL, before.Results[i].URL)
		}
		if after.Results[i].Title != before.Results[i].Title {
			t.Fatalf("neighbour %d title = %q after restart, want %q", i, after.Results[i].Title, before.Results[i].Title)
		}
	}
	if callsAfter, _, _ := fake.snap(); callsAfter != callsBefore {
		t.Fatalf("url lookup embedded after the restart (%d -> %d calls)", callsBefore, callsAfter)
	}

	// A query lookup still works against the reloaded index; the query itself has
	// to be embedded again because the in-process cache did not survive, which is
	// the documented and harmless half of the restart.
	q := env.post(t, "/exa/findSimilar", map[string]any{"query": "distributed search backends", "numResults": 5}, testKey)
	if q.status != http.StatusOK {
		t.Fatalf("query findSimilar status %d: %s", q.status, q.body)
	}
	var byQuery exaFindSimilarBody
	if err := json.Unmarshal(q.body, &byQuery); err != nil {
		t.Fatal(err)
	}
	if len(byQuery.Results) == 0 {
		t.Fatalf("query lookup found nothing in the reloaded index: %s", q.body)
	}
	if calls, _, _ := fake.snap(); calls == callsBefore {
		t.Fatal("the query was served without asking the embedder")
	}
}

// TestSemanticIndexWithFileStoreKeepsMemoryStoreRanking guards the promise that
// VECTOR_STORE=file changes durability, not answers: the same pages and query
// must rank identically on both backends.
func TestSemanticIndexWithFileStoreKeepsMemoryStoreRanking(t *testing.T) {
	ctx := context.Background()
	emb := embed.NewHashEmbedder()
	cfg := testSemanticConfig()
	file, err := vector.NewFileStore(vector.Options{
		Path: filepath.Join(t.TempDir(), "index.gob"), MaxDocs: 20, TTL: cfg.SemanticIndexTTL, Log: testLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	mem := vector.NewMemoryStore(vector.Config{MaxDocs: 20, TTL: cfg.SemanticIndexTTL})
	pages := []struct {
		url, title, body string
	}{
		{"https://example.test/hybrid", "Hybrid retrieval", "hybrid retrieval merges vector and lexical search"},
		{"https://example.test/vector", "Vector search", "vector search returns nearest neighbours from an embedding index"},
		{"https://example.test/bread", "Sourdough", "a sourdough starter needs flour, water and a warm kitchen"},
	}
	fileIdx := newSemanticIndex(cfg, emb, file, testLogger())
	memIdx := newSemanticIndex(cfg, emb, mem, testLogger())
	for _, p := range pages {
		fileIdx.Index(ctx, p.url, p.title, p.body)
		memIdx.Index(ctx, p.url, p.title, p.body)
	}
	fileHits, fileOK, err := fileIdx.SimilarToURL(ctx, pages[0].url, 5)
	if err != nil || !fileOK {
		t.Fatalf("file SimilarToURL = %v, %v", err, fileOK)
	}
	memHits, memOK, err := memIdx.SimilarToURL(ctx, pages[0].url, 5)
	if err != nil || !memOK {
		t.Fatalf("memory SimilarToURL = %v, %v", err, memOK)
	}
	if len(fileHits) != len(memHits) {
		t.Fatalf("hits = %d (file) vs %d (memory)", len(fileHits), len(memHits))
	}
	for i := range memHits {
		if fileHits[i].ID != memHits[i].ID || fileHits[i].Score != memHits[i].Score {
			t.Fatalf("hit %d = %+v (file) vs %+v (memory)", i, fileHits[i], memHits[i])
		}
	}
}
