package embed

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHashEmbedderDeterministic(t *testing.T) {
	h := NewHashEmbedder()
	ctx := context.Background()
	a, err := h.Embed(ctx, []string{"distributed search backends", "vector retrieval"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := h.Embed(ctx, []string{"distributed search backends", "vector retrieval"})
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 2 || len(a[1]) != HashDim {
		t.Fatalf("got %d vectors", len(a))
	}
	for i := range a {
		for j := range a[i] {
			if a[i][j] != b[i][j] {
				t.Fatalf("vector %d differs at %d: %v != %v", i, j, a[i][j], b[i][j])
			}
		}
	}
	// Same word order must not matter for the bag-of-words part, and a
	// different text must not produce the same vector.
	c, err := h.Embed(ctx, []string{"nothing alike here at all"})
	if err != nil {
		t.Fatal(err)
	}
	if testCosine(a[0], c[0]) > 0.2 {
		t.Fatalf("unrelated text scored %.3f, expected low similarity", testCosine(a[0], c[0]))
	}
}

func TestHashEmbedderDimAndName(t *testing.T) {
	h := NewHashEmbedder()
	if h.Dim() != HashDim || HashDim != 256 {
		t.Fatalf("Dim() = %d, want 256", h.Dim())
	}
	if !strings.HasPrefix(h.Name(), "hash-") {
		t.Fatalf("Name() = %q", h.Name())
	}
	vecs, err := h.Embed(context.Background(), []string{"a text with several words"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs[0]) != h.Dim() {
		t.Fatalf("vector width %d != Dim() %d", len(vecs[0]), h.Dim())
	}
}

func TestHashEmbedderNormalized(t *testing.T) {
	h := NewHashEmbedder()
	texts := []string{
		"distributed search backends combine discovery extraction and reranking",
		"short one",
		"Ünïcode wörds with digits 12345 and punctuation: hello, world!",
		"",
		"!!! ??? ...",
	}
	vecs, err := h.Embed(context.Background(), texts)
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != len(texts) {
		t.Fatalf("got %d vectors for %d texts", len(vecs), len(texts))
	}
	for i, v := range vecs {
		var sum float64
		nan := false
		for _, f := range v {
			if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
				nan = true
			}
			sum += float64(f) * float64(f)
		}
		if nan {
			t.Fatalf("text %d produced NaN/Inf", i)
		}
		// Text with no tokens has no direction; everything else must be unit
		// length so a cosine comparison is well defined.
		empty := i >= 3
		if empty {
			if sum != 0 {
				t.Fatalf("empty text %d produced non-zero vector", i)
			}
			continue
		}
		if math.Abs(math.Sqrt(sum)-1) > 1e-5 {
			t.Fatalf("text %d not L2-normalized: |v| = %f", i, math.Sqrt(sum))
		}
	}
}

func TestHashEmbedderRelatedDocsRankAboveUnrelated(t *testing.T) {
	h := NewHashEmbedder()
	docs := []string{
		"vector retrieval and lexical retrieval fail in different ways; hybrid pipelines merge candidate sets",
		"hybrid retrieval pipelines merge vector and lexical candidate sets before reranking",
		"a sourdough starter needs flour water and a warm kitchen",
	}
	vecs, err := h.Embed(context.Background(), append([]string{"hybrid vector retrieval candidate sets"}, docs...))
	if err != nil {
		t.Fatal(err)
	}
	query := vecs[0]
	related1 := testCosine(query, vecs[1])
	related2 := testCosine(query, vecs[2])
	unrelated := testCosine(query, vecs[3])
	if related1 <= unrelated || related2 <= unrelated {
		t.Fatalf("related docs (%.3f, %.3f) must outrank the unrelated one (%.3f)", related1, related2, unrelated)
	}
}

func TestHTTPEmbedderBatchesAndAuth(t *testing.T) {
	var calls, inputs atomic.Int64
	var gotAuth, gotModel, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		var req embeddingsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotModel = req.Model
		inputs.Add(int64(len(req.Input)))
		data := make([]map[string]any, len(req.Input))
		for i, in := range req.Input {
			// Dimension derived from the text so ordering is checkable.
			data[i] = map[string]any{"index": i, "embedding": []float32{float32(len(in)), 1, 0}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	h := NewHTTPEmbedder(srv.URL+"/", "text-embedding-3-small", "secret-key")
	if h.Dim() != 0 {
		t.Fatalf("Dim() before first call = %d, want 0 (unknown)", h.Dim())
	}
	texts := make([]string, 40)
	for i := range texts {
		texts[i] = strings.Repeat("x", i+1)
	}
	vecs, err := h.Embed(context.Background(), texts)
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != len(texts) {
		t.Fatalf("got %d vectors for %d inputs", len(vecs), len(texts))
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2 batches of 32", calls.Load())
	}
	if inputs.Load() != int64(len(texts)) {
		t.Fatalf("inputs = %d, want %d", inputs.Load(), len(texts))
	}
	if gotAuth != "Bearer secret-key" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotModel != "text-embedding-3-small" {
		t.Fatalf("model = %q", gotModel)
	}
	if gotPath != "/v1/embeddings" {
		t.Fatalf("path = %q, want /v1/embeddings", gotPath)
	}
	if vecs[0][0] != 1 || vecs[39][0] != 40 {
		t.Fatalf("responses out of order: %v %v", vecs[0], vecs[39])
	}
	if h.Dim() != 3 {
		t.Fatalf("Dim() = %d, want 3 from the response", h.Dim())
	}
	if h.Name() != "http:text-embedding-3-small" {
		t.Fatalf("Name() = %q", h.Name())
	}
}

func TestHTTPEmbedderEndpointShapes(t *testing.T) {
	cases := map[string]string{
		"http://emb:80":                         "http://emb:80/v1/embeddings",
		"http://emb:80/":                        "http://emb:80/v1/embeddings",
		"http://emb:80/v1":                      "http://emb:80/v1/embeddings",
		"http://emb:80/v1/":                     "http://emb:80/v1/embeddings",
		"https://api.example.com/v1/embeddings": "https://api.example.com/v1/embeddings",
	}
	for in, want := range cases {
		if got := embeddingsEndpoint(in); got != want {
			t.Errorf("embeddingsEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHTTPEmbedderErrors(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		texts   []string
	}{
		{
			name: "http status",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "nope", http.StatusInternalServerError)
			},
			texts: []string{"x"},
		},
		{
			name: "error object with 200",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "quota"}})
			},
			texts: []string{"x"},
		},
		{
			name: "count mismatch",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
			},
			texts: []string{"x"},
		},
		{
			name: "bad index",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{
					map[string]any{"index": 7, "embedding": []float32{1, 0}},
				}})
			},
			texts: []string{"x"},
		},
		{
			name: "empty vector",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{
					map[string]any{"index": 0, "embedding": []float32{}},
				}})
			},
			texts: []string{"x"},
		},
		{
			name: "not json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, "<html>gateway</html>")
			},
			texts: []string{"x"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			h := NewHTTPEmbedder(srv.URL, "m", "")
			vecs, err := h.Embed(context.Background(), tc.texts)
			if err == nil {
				t.Fatalf("expected error, got %v", vecs)
			}
			if !strings.Contains(err.Error(), "embeddings") {
				t.Fatalf("error is not wrapped with context: %v", err)
			}
			if h.Dim() != 0 {
				t.Fatalf("Dim() = %d after a failed call, want 0", h.Dim())
			}
		})
	}
}

func TestHTTPEmbedderEmptyInput(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer srv.Close()
	vecs, err := NewHTTPEmbedder(srv.URL, "m", "").Embed(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 0 || calls.Load() != 0 {
		t.Fatalf("empty input made %d calls and returned %d vectors", calls.Load(), len(vecs))
	}
}

func TestEmbeddersHonourContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewHashEmbedder().Embed(ctx, []string{"x"}); err == nil {
		t.Fatal("cancelled context must not be ignored")
	}
}

// testCosine is the same definition the index uses; kept local so this package
// does not depend on internal/vector just for a test helper.
func testCosine(a, b []float32) float64 {
	n := min(len(a), len(b))
	var dot, na, nb float64
	for i := 0; i < n; i++ {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
