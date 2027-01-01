package api

// POST /news is the /search pipeline with the news intent, so these tests assert
// the three things that are actually different about it: what reaches the
// provider (categories=news), that the misspelling of the same intent shares one
// cache entry, and the news-specific defaults (`include_published_date`, `days`).
// Everything else is covered by the /search tests, because it is the same code.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
)

// recordingSearx is a fake SearXNG that remembers what it was asked.
//
// The news endpoint's whole contract is "the provider query says news", so the
// assertion has to be on the outgoing request rather than on the response.
type recordingSearx struct {
	server *httptest.Server
	mu     sync.Mutex
	got    []url.Values
	// targets are the page URLs answered with. newTestEnv builds its own site
	// server, so they are filled in once it exists and before any request runs.
	targets []string
}

func newRecordingSearx(t *testing.T) *recordingSearx {
	t.Helper()
	rec := &recordingSearx{}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		q := r.URL.Query()
		rec.mu.Lock()
		rec.got = append(rec.got, q)
		targets := append([]string(nil), rec.targets...)
		rec.mu.Unlock()
		results := make([]map[string]any, 0, len(targets))
		for i, u := range targets {
			results = append(results, map[string]any{
				"url":           u,
				"title":         fmt.Sprintf("Breaking story %d", i),
				"content":       fmt.Sprintf("Snippet %d about today's headlines", i),
				"engine":        "bing news",
				"score":         0.9 - float64(i)*0.05,
				"publishedDate": "Tue, 11 Mar 2025 17:00:00 GMT",
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"query": q.Get("q"), "results": results})
	}))
	t.Cleanup(rec.server.Close)
	return rec
}

func (r *recordingSearx) setTargets(urls []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.targets = append([]string(nil), urls...)
}

func (r *recordingSearx) requests() []url.Values {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]url.Values(nil), r.got...)
}

// only returns the single discovery request the pipeline is expected to make.
func (r *recordingSearx) only(t *testing.T) url.Values {
	t.Helper()
	got := r.requests()
	if len(got) != 1 {
		t.Fatalf("SearXNG received %d requests, want exactly 1: %v", len(got), got)
	}
	return got[0]
}

// newsTestEnv wires the API to the recording provider.
func newsTestEnv(t *testing.T) (*testEnv, *recordingSearx) {
	t.Helper()
	rec := newRecordingSearx(t)
	env := newTestEnv(t, map[string]string{"SEARXNG_URL": rec.server.URL})
	rec.setTargets(env.htmlURL)
	return env, rec
}

func TestNewsForcesNewsCategory(t *testing.T) {
	env, rec := newsTestEnv(t)
	res := env.post(t, "/news", map[string]any{"query": "central bank decision", "max_results": 3}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("news status %d: %s", res.status, res.body)
	}
	q := rec.only(t)
	if got := q.Get("categories"); got != "news" {
		t.Fatalf("provider categories = %q, want news (full query: %s)", got, q.Encode())
	}
	// The configured SEARCH_ENGINES list is general-web. Sending it with
	// categories=news intersects it with the news engines and can return zero
	// results even when SearXNG has news engines available.
	if got := q.Get("engines"); got != "" {
		t.Fatalf("news provider engines = %q, want empty (let SearXNG pick news engines)", got)
	}
	if got := q.Get("q"); got != "central bank decision" {
		t.Fatalf("provider q = %q", got)
	}
	var out SearchResponse
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, res.body)
	}
	if out.Query != "central bank decision" || len(out.Results) == 0 {
		t.Fatalf("unexpected response: %s", res.body)
	}
	if out.Images == nil {
		t.Fatal("images must be an array, not null: /news returns the same SearchResponse as /search")
	}
}

// A caller that says topic=general on /news still gets news. The endpoint is the
// intent; the field is a hint the route overrides.
func TestNewsOverridesTopicField(t *testing.T) {
	env, rec := newsTestEnv(t)
	res := env.post(t, "/news", map[string]any{"query": "election result", "topic": "general", "max_results": 2}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	if got := rec.only(t).Get("categories"); got != "news" {
		t.Fatalf("provider categories = %q, want news", got)
	}
}

// /search is unchanged: no topic means general, topic=news means news.
func TestSearchCategoriesUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name string
		body map[string]any
		want string
	}{
		{"no topic", map[string]any{"query": "plain query", "max_results": 2}, "general"},
		{"news topic", map[string]any{"query": "topic query", "topic": "news", "max_results": 2}, "news"},
		{"finance topic", map[string]any{"query": "finance query", "topic": "finance", "max_results": 2}, "news"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, rec := newsTestEnv(t)
			res := env.post(t, "/search", tc.body, testKey)
			if res.status != http.StatusOK {
				t.Fatalf("status %d: %s", res.status, res.body)
			}
			if got := rec.only(t).Get("categories"); got != tc.want {
				t.Fatalf("provider categories = %q, want %q", got, tc.want)
			}
		})
	}
}

// /news and /search {"topic":"news"} are the same request, so the second call must
// be answered from the entry the first one filled. This is the test that keeps a
// future "small helper" from becoming a second pipeline with its own cache: a
// second provider request would mean a second cache entry.
func TestNewsSharesSearchCacheEntry(t *testing.T) {
	env, rec := newsTestEnv(t)
	payload := map[string]any{"query": "shared cache query", "max_results": 3}
	first := env.post(t, "/news", payload, testKey)
	if first.status != http.StatusOK {
		t.Fatalf("news status %d: %s", first.status, first.body)
	}
	if got := len(rec.requests()); got != 1 {
		t.Fatalf("provider requests after /news = %d, want 1", got)
	}
	searchBody := map[string]any{"query": "shared cache query", "max_results": 3, "topic": "news"}
	second := env.post(t, "/search", searchBody, testKey)
	if second.status != http.StatusOK {
		t.Fatalf("search status %d: %s", second.status, second.body)
	}
	if got := len(rec.requests()); got != 1 {
		t.Fatalf("the spelling topic=news missed the /news cache entry: provider requests = %d, want 1 (X-Timing: %q)",
			got, second.header.Get("X-Timing"))
	}
	var a, b SearchResponse
	_ = json.Unmarshal(first.body, &a)
	_ = json.Unmarshal(second.body, &b)
	if len(a.Results) != len(b.Results) {
		t.Fatalf("result count differs: %d vs %d", len(a.Results), len(b.Results))
	}
	for i := range a.Results {
		if a.Results[i].URL != b.Results[i].URL {
			t.Fatalf("result %d differs: %s vs %s", i, a.Results[i].URL, b.Results[i].URL)
		}
	}
}

func TestNewsValidationAndAuth(t *testing.T) {
	env, _ := newsTestEnv(t)
	if res := env.post(t, "/news", map[string]any{"query": ""}, testKey); res.status != http.StatusBadRequest {
		t.Fatalf("missing query => %d, want 400 (%s)", res.status, res.body)
	}
	if res := env.post(t, "/news", map[string]any{}, testKey); res.status != http.StatusBadRequest {
		t.Fatalf("absent query => %d, want 400 (%s)", res.status, res.body)
	}
	if res := env.post(t, "/news", map[string]any{"query": "q", "max_results": 50}, testKey); res.status != http.StatusBadRequest {
		t.Fatalf("max_results => %d, want 400 (%s)", res.status, res.body)
	}
	if res := env.post(t, "/news", map[string]any{"query": "q"}, ""); res.status != http.StatusUnauthorized {
		t.Fatalf("missing key => %d, want 401", res.status)
	}
	if res := env.post(t, "/news", map[string]any{"query": "q"}, "wrong"); res.status != http.StatusUnauthorized {
		t.Fatalf("wrong key => %d, want 401", res.status)
	}
	// The legacy body credential works on /news exactly as it does on /search.
	if res := env.post(t, "/news", map[string]any{"query": "body key query", "api_key": testKey, "max_results": 1}, ""); res.status != http.StatusOK {
		t.Fatalf("body api_key => %d (%s)", res.status, res.body)
	}
}

// The news topic always reports the publication date, whether the caller asked
// for it or not, and /news inherits that from the topic rather than from a flag.
func TestNewsReportsPublishedDates(t *testing.T) {
	env, _ := newsTestEnv(t)
	res := env.post(t, "/news", map[string]any{"query": "dated story", "max_results": 2}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	var out SearchResponse
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Results) == 0 || out.Results[0].PublishedDate == nil {
		t.Fatalf("news result without published_date: %s", res.body)
	}
}

func TestNewsTimeRangeFromDays(t *testing.T) {
	cases := []struct {
		days int
		want string
	}{
		{1, "day"},
		{3, "week"},
		{7, "week"},
		{14, "month"},
		{31, "month"},
		{90, "year"},
		{365, "year"},
		{400, ""},
		{3650, ""},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("days=%d", tc.days), func(t *testing.T) {
			if got := newsTimeRange(tc.days); got != tc.want {
				t.Fatalf("newsTimeRange(%d) = %q, want %q", tc.days, got, tc.want)
			}
		})
	}
}

func TestNewsDaysReachTheProvider(t *testing.T) {
	env, rec := newsTestEnv(t)
	res := env.post(t, "/news", map[string]any{"query": "last three days", "days": 3, "max_results": 2}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	if got := rec.only(t).Get("time_range"); got != "week" {
		t.Fatalf("time_range = %q, want week (days=3 rounds up)", got)
	}

	// An explicit window is not overridden by days.
	env2, rec2 := newsTestEnv(t)
	res = env2.post(t, "/news", map[string]any{"query": "explicit window", "days": 3, "time_range": "day", "max_results": 2}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	if got := rec2.only(t).Get("time_range"); got != "day" {
		t.Fatalf("time_range = %q, want day: an explicit window wins over days", got)
	}

	// A window longer than a year has no containing time_range, so none is sent.
	env3, rec3 := newsTestEnv(t)
	res = env3.post(t, "/news", map[string]any{"query": "two year window", "days": 400, "max_results": 2}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	if got := rec3.only(t).Get("time_range"); got != "" {
		t.Fatalf("time_range = %q, want it unset for a 400-day window", got)
	}
}

func TestNewsDaysOutOfRange(t *testing.T) {
	env, _ := newsTestEnv(t)
	for _, days := range []int{0, -1, newsDaysMax + 1} {
		res := env.post(t, "/news", map[string]any{"query": "bad days", "days": days}, testKey)
		if res.status != http.StatusBadRequest {
			t.Fatalf("days=%d => %d, want 400 (%s)", days, res.status, res.body)
		}
	}
}

// `days` is a news-topic field. A general search keeps ignoring it, which is the
// behaviour it had before /news existed.
func TestSearchGeneralIgnoresDays(t *testing.T) {
	env, rec := newsTestEnv(t)
	res := env.post(t, "/search", map[string]any{"query": "general days query", "days": 3, "max_results": 2}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	if got := rec.only(t).Get("time_range"); got != "" {
		t.Fatalf("time_range = %q, want it unset for a general search", got)
	}
}
