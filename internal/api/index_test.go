package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/cache"
	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/extract"
	"github.com/astralabs/tavilyd/internal/index"
	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/search"
	"github.com/astralabs/tavilyd/internal/security"
)

const (
	indexAdminSecret = "index-admin-secret-for-tests"
	indexCustomerKey = "index-customer-key-for-tests"
)

// fakeFetcher is the page fetch POST /index drives; it records every URL so a
// test can prove what was (and was not) fetched.
type fakeFetcher struct {
	mu    sync.Mutex
	pages map[string]*extract.Article
	errs  map[string]error
	calls []string
}

func newFakeFetcher() *fakeFetcher {
	return &fakeFetcher{pages: map[string]*extract.Article{}, errs: map[string]error{}}
}

func (f *fakeFetcher) page(rawURL, title, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pages[rawURL] = &extract.Article{Title: title, Text: text, Markdown: text}
}

func (f *fakeFetcher) fail(rawURL string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[rawURL] = err
}

func (f *fakeFetcher) FetchPage(_ context.Context, rawURL, _ string, _ bool) (*extract.Article, int, error) {
	f.mu.Lock()
	f.calls = append(f.calls, rawURL)
	f.mu.Unlock()
	if err, ok := f.errs[rawURL]; ok {
		return nil, 0, err
	}
	if art, ok := f.pages[rawURL]; ok {
		return art, 1, nil
	}
	return nil, 0, errors.New("unexpected url")
}

func (f *fakeFetcher) fetched() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// indexEnvOpts describes one system under test; the zero value is the fully
// wired deployment.
type indexEnvOpts struct {
	noIndex  bool   // do not build an index at all (INDEX_ENABLED off)
	noAdmin  bool   // do not configure ADMIN_KEY
	adminKey string // overrides indexAdminSecret
}

type indexEnv struct {
	srv       *Server
	handler   http.Handler
	idx       *index.Index
	fetcher   *fakeFetcher
	discovery *atomic.Int64
	cache     *cache.Cache
	path      string
}

// newIndexEnv wires a server whose discovery backend counts calls and whose page
// fetcher is local: every assertion in this file runs without a network.
func newIndexEnv(t *testing.T, opts indexEnvOpts) *indexEnv {
	t.Helper()
	var discoveryHits atomic.Int64
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		discoveryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"query":"q","results":[]}`)
	}))
	t.Cleanup(discovery.Close)

	path := filepath.Join(t.TempDir(), "corpus.gob")
	env := map[string]string{
		"HTTP_ADDR":         ":0",
		"SEARXNG_URL":       discovery.URL,
		"REDIS_URL":         "redis://127.0.0.1:1/0",
		"REDIS_TIMEOUT":     "20ms",
		"RATE_LIMIT_RPS":    "0",
		"LOG_LEVEL":         "error",
		"REQUEST_DEADLINE":  "2s",
		"FETCH_CONCURRENCY": "4",
		"INDEX_ENABLED":     "on",
		"INDEX_PATH":        path,
		"INDEX_MAX_PAGES":   "1000",
	}
	cfg, err := config.LoadFrom(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	metrics := observability.NewMetrics()
	store, err := cache.New(cfg, log, metrics)
	if err != nil {
		t.Fatalf("cache: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var idx *index.Index
	if !opts.noIndex {
		idx, err = index.New(index.Options{Path: path, MaxDocs: cfg.IndexMaxPages, Logger: log})
		if err != nil {
			t.Fatalf("index: %v", err)
		}
		t.Cleanup(func() { _ = idx.Close() })
	}
	var admin *security.Authenticator
	if !opts.noAdmin {
		secret := opts.adminKey
		if secret == "" {
			secret = indexAdminSecret
		}
		admin = security.NewAuthenticator([]string{secret})
	}
	fetcher := newFakeFetcher()
	srv := NewServer(Deps{
		Config: cfg, Log: log, Metrics: metrics, Cache: store,
		Searcher:  search.NewClient(cfg, nil, log, metrics),
		Auth:      security.NewAuthenticator([]string{indexCustomerKey}),
		AdminAuth: admin,
		Limiter:   security.NewRateLimiter(cfg.RateLimitRPS, cfg.RateLimitBurst, time.Minute),
		Indexer:   idx,
		Fetcher:   fetcher,
	})
	return &indexEnv{
		srv: srv, handler: srv.Router(), idx: idx, fetcher: fetcher,
		discovery: &discoveryHits, cache: store, path: path,
	}
}

// do sends one request through the full router chain.
func (e *indexEnv) do(t *testing.T, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	return serveIndexRequest(t, e.handler, method, path, body, token)
}

func serveIndexRequest(t *testing.T, h http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeIndexBody(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
}

func requireIndexStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, want, rec.Body.String())
	}
}

// seedIndex stores one page through POST /index and insists that it worked, so a
// failure points at the first test that noticed.
func (e *indexEnv) seedIndex(t *testing.T, urls ...string) indexResponse {
	t.Helper()
	body, err := json.Marshal(indexRequest{URLs: urls})
	if err != nil {
		t.Fatal(err)
	}
	rec := e.do(t, http.MethodPost, "/index", string(body), indexAdminSecret)
	requireIndexStatus(t, rec, http.StatusCreated)
	var out indexResponse
	decodeIndexBody(t, rec, &out)
	return out
}

func TestIndexSeedRequiresAdmin(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{})
	e.fetcher.page("https://docs.example/probes", "Probes", "readiness")

	tests := []struct {
		name  string
		token string
		want  int
	}{
		{name: "no credential", token: "", want: http.StatusUnauthorized},
		{name: "wrong admin secret", token: "nope", want: http.StatusUnauthorized},
		{name: "customer key is not an admin key", token: indexCustomerKey, want: http.StatusUnauthorized},
		{name: "admin", token: indexAdminSecret, want: http.StatusCreated},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := e.do(t, http.MethodPost, "/index", `{"urls":["https://docs.example/probes"]}`, tc.token)
			requireIndexStatus(t, rec, tc.want)
		})
	}
}

func TestIndexSeedStoresPagesAndAnswersFromTheIndex(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{})
	e.fetcher.page("https://docs.example/probes",
		"Quokka readiness probes",
		"A quokka readiness probe tells the kubelet when a container can take traffic.")
	e.fetcher.fail("https://broken.example/page", errors.New("connection refused"))

	resp := e.seedIndex(t, "https://docs.example/probes", "https://broken.example/page")
	if resp.Indexed != 1 {
		t.Fatalf("indexed = %d, want 1", resp.Indexed)
	}
	fetched := e.fetcher.fetched()
	if len(fetched) != 2 {
		t.Fatalf("fetcher saw %v, want both urls", fetched)
	}
	for _, want := range []string{"https://docs.example/probes", "https://broken.example/page"} {
		if !slices.Contains(fetched, want) {
			t.Fatalf("fetcher never saw %s: %v", want, fetched)
		}
	}
	if len(resp.Failed) != 1 || resp.Failed[0].URL != "https://broken.example/page" {
		t.Fatalf("failed = %+v, want the broken URL", resp.Failed)
	}
	if resp.Failed[0].Error == "" {
		t.Fatal("a failed URL must carry a reason")
	}
	if _, err := filepath.Glob(e.path); err != nil {
		t.Fatalf("glob: %v", err)
	}

	// The seed is saved before the response, so a restart keeps it.
	reopened, err := index.New(index.Options{Path: e.path, MaxDocs: 1000})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got := reopened.Stats().Docs; got != 1 {
		t.Fatalf("reopened index holds %d docs, want 1", got)
	}

	rec := e.do(t, http.MethodGet, "/index/stats", "", "")
	requireIndexStatus(t, rec, http.StatusOK)
	var stats index.Stats
	decodeIndexBody(t, rec, &stats)
	if stats.Docs != 1 || stats.Terms == 0 || stats.Domains != 1 || stats.Bytes <= 0 || stats.Path != e.path {
		t.Fatalf("stats = %+v", stats)
	}

	rec = e.do(t, http.MethodPost, "/search", `{"query":"quokka","index_only":true}`, indexCustomerKey)
	requireIndexStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get(searchSourceHeader); got != searchSourceIndex {
		t.Fatalf("%s = %q, want %q", searchSourceHeader, got, searchSourceIndex)
	}
	var out SearchResponse
	decodeIndexBody(t, rec, &out)
	if len(out.Results) != 1 {
		t.Fatalf("results = %+v, want the seeded page", out.Results)
	}
	hit := out.Results[0]
	if hit.URL != "https://docs.example/probes" || hit.Title != "Quokka readiness probes" {
		t.Fatalf("result = %+v, want the seeded title and url", hit)
	}
	if hit.Content == "" || hit.Score <= 0 || hit.ID == "" {
		t.Fatalf("result = %+v, want content, a positive score and an id", hit)
	}
	if got := e.discovery.Load(); got != 0 {
		t.Fatalf("discovery was called %d times for an index_only search", got)
	}
}

func TestIndexSeedValidatesItsBody(t *testing.T) {
	tooMany := make([]string, indexSeedMaxURLs+1)
	for i := range tooMany {
		tooMany[i] = "https://docs.example/" + strings.Repeat("x", i+1)
	}
	tooManyBody, err := json.Marshal(indexRequest{URLs: tooMany})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		body string
		want int
	}{
		{name: "broken json", body: `{`, want: http.StatusUnprocessableEntity},
		{name: "missing urls", body: `{}`, want: http.StatusBadRequest},
		{name: "empty urls", body: `{"urls":[]}`, want: http.StatusBadRequest},
		{name: "blank urls", body: `{"urls":["  "]}`, want: http.StatusBadRequest},
		{name: "too many urls", body: string(tooManyBody), want: http.StatusBadRequest},
		{name: "not http", body: `{"urls":["ftp://docs.example/x"]}`, want: http.StatusBadRequest},
		{name: "relative url", body: `{"urls":["/docs/probes"]}`, want: http.StatusBadRequest},
		{name: "one bad url in a batch", body: `{"urls":["https://docs.example/ok","nope"]}`, want: http.StatusBadRequest},
	}
	e := newIndexEnv(t, indexEnvOpts{})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := e.do(t, http.MethodPost, "/index", tc.body, indexAdminSecret)
			requireIndexStatus(t, rec, tc.want)
		})
	}
	if got := e.idx.Stats().Docs; got != 0 {
		t.Fatalf("docs = %d after rejected bodies, want 0", got)
	}
}

func TestIndexSeedAcceptsABareStringURL(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{})
	e.fetcher.page("https://docs.example/single", "Single", "lonely page")
	resp := e.seedIndex(t, "https://docs.example/single")
	if resp.Indexed != 1 || len(resp.Failed) != 0 {
		t.Fatalf("response = %+v", resp)
	}
	if fetched := e.fetcher.fetched(); len(fetched) != 1 {
		t.Fatalf("fetcher saw %v, want one url", fetched)
	}
}

func TestIndexSeedFetchesEachUrlOnce(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{})
	e.fetcher.page("https://docs.example/dup", "Dup", "duplicate page")
	resp := e.seedIndex(t, "https://docs.example/dup", "https://docs.example/dup")
	if resp.Indexed != 1 {
		t.Fatalf("indexed = %d, want 1", resp.Indexed)
	}
	if fetched := e.fetcher.fetched(); len(fetched) != 1 {
		t.Fatalf("fetcher saw %v, want the duplicate removed before fetching", fetched)
	}
	if got := e.idx.Stats().Docs; got != 1 {
		t.Fatalf("docs = %d, want 1", got)
	}
}

func TestIndexDelete(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{})
	e.fetcher.page("https://docs.example/a", "Alpha", "aardvark")
	e.fetcher.page("https://docs.example/b", "Beta", "bandicoot")
	// A bare-string body is the documented single-URL form.
	if resp := e.seedIndex(t, "https://docs.example/a", "https://docs.example/b"); resp.Indexed != 2 {
		t.Fatalf("seeded %d pages, want 2", resp.Indexed)
	}

	rec := e.do(t, http.MethodDelete, "/index?url=https%3A%2F%2Fdocs.example%2Fa", "", indexAdminSecret)
	requireIndexStatus(t, rec, http.StatusNoContent)
	if rec.Body.Len() != 0 {
		t.Fatalf("204 carried a body: %q", rec.Body.String())
	}

	rec = e.do(t, http.MethodPost, "/search", `{"query":"aardvark","index_only":true}`, indexCustomerKey)
	var out SearchResponse
	decodeIndexBody(t, rec, &out)
	if len(out.Results) != 0 {
		t.Fatalf("a deleted page is still searchable: %+v", out.Results)
	}

	rec = e.do(t, http.MethodDelete, "/index?url=https%3A%2F%2Fdocs.example%2Fa", "", indexAdminSecret)
	requireIndexStatus(t, rec, http.StatusNotFound)

	rec = e.do(t, http.MethodDelete, "/index", "", indexAdminSecret)
	requireIndexStatus(t, rec, http.StatusBadRequest)

	rec = e.do(t, http.MethodDelete, "/index?url=nope", "", indexAdminSecret)
	requireIndexStatus(t, rec, http.StatusBadRequest)

	rec = e.do(t, http.MethodDelete, "/index?url=https%3A%2F%2Fdocs.example%2Fb", "", "")
	requireIndexStatus(t, rec, http.StatusUnauthorized)

	if got := e.idx.Stats().Docs; got != 1 {
		t.Fatalf("docs = %d after one delete, want 1", got)
	}
}

func TestIndexRoutesAbsentWithoutIndex(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{noIndex: true})
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/index"},
		{http.MethodGet, "/index/stats"},
		{http.MethodDelete, "/index?url=https%3A%2F%2Fdocs.example%2Fa"},
	} {
		rec := e.do(t, tc.method, tc.path, `{"urls":["https://docs.example/a"]}`, indexAdminSecret)
		requireIndexStatus(t, rec, http.StatusNotFound)
	}
}

func TestIndexWriteRoutesAbsentWithoutAdminKey(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{noAdmin: true})

	rec := e.do(t, http.MethodPost, "/index", `{"urls":["https://docs.example/a"]}`, indexAdminSecret)
	requireIndexStatus(t, rec, http.StatusNotFound)
	rec = e.do(t, http.MethodDelete, "/index?url=https%3A%2F%2Fdocs.example%2Fa", "", indexAdminSecret)
	requireIndexStatus(t, rec, http.StatusNotFound)

	// The read-only route stays mounted: watching an empty corpus is exactly what
	// an operator without ADMIN_KEY can still do.
	rec = e.do(t, http.MethodGet, "/index/stats", "", "")
	requireIndexStatus(t, rec, http.StatusOK)
	var stats index.Stats
	decodeIndexBody(t, rec, &stats)
	if stats.Docs != 0 {
		t.Fatalf("docs = %d, want an empty corpus", stats.Docs)
	}
}

func TestSearchIndexOnlyNeverCallsDiscovery(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{})
	e.fetcher.page("https://docs.example/probes", "Probes", "readiness probe")
	e.seedIndex(t, "https://docs.example/probes")

	// Control: an ordinary search does reach discovery, which is what makes the
	// zero below meaningful.
	rec := e.do(t, http.MethodPost, "/search", `{"query":"probes"}`, indexCustomerKey)
	if got := e.discovery.Load(); got == 0 {
		t.Fatalf("control search did not reach discovery (status %d, body %s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get(searchSourceHeader) != "" {
		t.Fatalf("a discovery search must not set %s", searchSourceHeader)
	}
	before := e.discovery.Load()

	rec = e.do(t, http.MethodPost, "/search", `{"query":"probes","index_only":true}`, indexCustomerKey)
	requireIndexStatus(t, rec, http.StatusOK)
	var out SearchResponse
	decodeIndexBody(t, rec, &out)
	if len(out.Results) != 1 {
		t.Fatalf("results = %+v, want the local hit", out.Results)
	}
	if got := e.discovery.Load(); got != before {
		t.Fatalf("discovery calls went from %d to %d during an index_only search", before, got)
	}
}

func TestSearchIndexOnlyEmptyIsANormalAnswer(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{})
	e.fetcher.page("https://docs.example/probes", "Probes", "readiness probe")
	e.seedIndex(t, "https://docs.example/probes")

	rec := e.do(t, http.MethodPost, "/search", `{"query":"platypus","index_only":true}`, indexCustomerKey)
	requireIndexStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get(searchSourceHeader); got != searchSourceIndex {
		t.Fatalf("%s = %q, want %q", searchSourceHeader, got, searchSourceIndex)
	}
	if !strings.Contains(rec.Body.String(), `"results":[]`) {
		t.Fatalf("body = %s, want an empty results array", rec.Body.String())
	}
	if got := e.discovery.Load(); got != 0 {
		t.Fatalf("discovery was called %d times for an empty local answer", got)
	}
}

func TestSearchIndexOnlyWithoutIndexIsDisabled(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{noIndex: true})

	rec := e.do(t, http.MethodPost, "/search", `{"query":"probes","index_only":true}`, indexCustomerKey)
	requireIndexStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get(searchSourceHeader); got != searchSourceDisabled {
		t.Fatalf("%s = %q, want %q", searchSourceHeader, got, searchSourceDisabled)
	}
	if !strings.Contains(rec.Body.String(), `"results":[]`) {
		t.Fatalf("body = %s, want an empty results array", rec.Body.String())
	}
	if got := e.discovery.Load(); got != 0 {
		t.Fatalf("discovery was called %d times with the index off", got)
	}
}

func TestSearchIndexOnlyKeepsAuthAndValidation(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{})
	e.fetcher.page("https://docs.example/probes", "Probes", "readiness probe")
	e.seedIndex(t, "https://docs.example/probes")

	tests := []struct {
		name  string
		body  string
		token string
		want  int
	}{
		{name: "no key", body: `{"query":"probes","index_only":true}`, want: http.StatusUnauthorized},
		{name: "wrong key", body: `{"query":"probes","index_only":true}`, token: "nope", want: http.StatusUnauthorized},
		{name: "missing query", body: `{"index_only":true}`, token: indexCustomerKey, want: http.StatusBadRequest},
		{name: "zero max_results", body: `{"query":"probes","index_only":true,"max_results":0}`, token: indexCustomerKey, want: http.StatusBadRequest},
		{name: "stream with index_only", body: `{"query":"probes","index_only":true,"stream":true}`, token: indexCustomerKey, want: http.StatusBadRequest},
		{name: "snapshot with index_only", body: `{"query":"probes","index_only":true,"search_depth":"snapshot","snapshot_id":"20260101"}`, token: indexCustomerKey, want: http.StatusBadRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := e.do(t, http.MethodPost, "/search", tc.body, tc.token)
			requireIndexStatus(t, rec, tc.want)
		})
	}
}

func TestSearchIndexOnlyTruncatesContent(t *testing.T) {
	long := strings.Repeat("quokka ", 400) + "needle"
	e := newIndexEnv(t, indexEnvOpts{})
	e.fetcher.page("https://docs.example/long", "Long", long)
	e.seedIndex(t, "https://docs.example/long")

	rec := e.do(t, http.MethodPost, "/search", `{"query":"quokka","index_only":true}`, indexCustomerKey)
	requireIndexStatus(t, rec, http.StatusOK)
	var out SearchResponse
	decodeIndexBody(t, rec, &out)
	if len(out.Results) != 1 {
		t.Fatalf("results = %+v", out.Results)
	}
	content := out.Results[0].Content
	if got := len([]rune(content)); got > indexExcerptRunes {
		t.Fatalf("content is %d runes, want <= %d", got, indexExcerptRunes)
	}
	if !strings.HasPrefix(strings.TrimSpace(long), content) {
		t.Fatalf("content is not the head of the page: %q", content)
	}
	if strings.Contains(content, "needle") {
		t.Fatal("content includes the tail of the page")
	}
}

func TestSearchIndexOnlyHonoursMaxResults(t *testing.T) {
	e := newIndexEnv(t, indexEnvOpts{})
	for _, name := range []string{"a", "b", "c"} {
		url := "https://docs.example/" + name
		e.fetcher.page(url, "Quokka "+name, "quokka marsupial")
		e.seedIndex(t, url)
	}
	rec := e.do(t, http.MethodPost, "/search", `{"query":"quokka","index_only":true,"max_results":2}`, indexCustomerKey)
	requireIndexStatus(t, rec, http.StatusOK)
	var out SearchResponse
	decodeIndexBody(t, rec, &out)
	if len(out.Results) != 2 {
		t.Fatalf("results = %d, want max_results 2", len(out.Results))
	}
}

func TestIndexExcerpt(t *testing.T) {
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{name: "short text is unchanged", in: "  hello world  ", n: 50, want: "hello world"},
		{name: "cuts at a word boundary", in: "alpha beta gamma delta", n: 12, want: "alpha beta"},
		{name: "keeps a long word whole", in: "abcdefghijklmnop", n: 8, want: "abcdefgh"},
		{name: "rune safe", in: "日本語のテキストです", n: 4, want: "日本語の"},
		{name: "empty", in: "", n: 10, want: ""},
		{name: "zero budget", in: "text", n: 0, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := indexExcerpt(tc.in, tc.n); got != tc.want {
				t.Fatalf("indexExcerpt(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
		})
	}
}
