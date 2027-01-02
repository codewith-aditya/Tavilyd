package api

// POST /images: the pieces worth testing are the SearXNG field mapping (the wire
// names are not ours), the per-query status model (a fan-out that loses one
// engine must still answer), and the limits an agent hits first. The tests drive
// a fake SearXNG over HTTP rather than the mapping functions directly, so the
// outgoing query - categories=images, no general engines list, the mapped
// time_range - is asserted as well.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// imageSearx is a fake SearXNG that answers categories=images.
type imageSearx struct {
	server *httptest.Server
	mu     sync.Mutex
	got    []url.Values
	// inflight and peak measure how many requests are open at once, which is how
	// the bounded concurrency is observed from the outside.
	inflight int
	peak     int
	// respond answers one query. A nil respond answers every query with the
	// default single image.
	respond func(query string, w http.ResponseWriter)
}

func newImageSearx(t *testing.T) *imageSearx {
	t.Helper()
	f := &imageSearx{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		q := r.URL.Query()
		f.mu.Lock()
		f.got = append(f.got, q)
		f.inflight++
		if f.inflight > f.peak {
			f.peak = f.inflight
		}
		respond := f.respond
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.inflight--
			f.mu.Unlock()
		}()
		if respond != nil {
			respond(q.Get("q"), w)
			return
		}
		writeSearxImages(w, q.Get("q"), []map[string]any{
			searxImage("https://img.example/default.png", map[string]any{
				"url": "https://example.com/default", "title": "default", "resolution": "100x50", "img_format": "png",
			}),
		})
	}))
	t.Cleanup(f.server.Close)
	return f
}

// writeSearxImages emits a SearXNG images response.
func writeSearxImages(w http.ResponseWriter, query string, results []map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"query": query, "results": results})
}

// searxImage builds one SearXNG image row. The keys are SearXNG's own spellings,
// because that is what the mapping has to read.
func searxImage(imgSrc string, extra map[string]any) map[string]any {
	row := map[string]any{"img_src": imgSrc, "engine": "bing images", "score": 1.0, "category": "images"}
	if imgSrc == "" {
		delete(row, "img_src")
	}
	for k, v := range extra {
		row[k] = v
	}
	return row
}

func (f *imageSearx) requests() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.got...)
}

// forQuery returns the requests that carried one q value.
func (f *imageSearx) forQuery(query string) []url.Values {
	var out []url.Values
	for _, q := range f.requests() {
		if q.Get("q") == query {
			out = append(out, q)
		}
	}
	return out
}

func (f *imageSearx) only(t *testing.T) url.Values {
	t.Helper()
	got := f.requests()
	if len(got) != 1 {
		t.Fatalf("SearXNG received %d requests, want exactly 1: %v", len(got), got)
	}
	return got[0]
}

func (f *imageSearx) peakInflight() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.peak
}

// imagesTestEnv wires the API to the fake image provider.
func imagesTestEnv(t *testing.T, fake *imageSearx, overrides map[string]string) *testEnv {
	t.Helper()
	env := map[string]string{"SEARXNG_URL": fake.server.URL}
	for k, v := range overrides {
		env[k] = v
	}
	return newTestEnv(t, env)
}

func decodeImages(t *testing.T, body []byte) ImageSearchResponse {
	t.Helper()
	var out ImageSearchResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode images response: %v (%s)", err, body)
	}
	return out
}

// TestImagesMapsSearxImageFields is the mapping contract: img_src is url,
// thumbnail_src is thumbnail, url is source_url, img_format becomes format, and
// the resolution field becomes width/height in all three spellings SearXNG uses.
func TestImagesMapsSearxImageFields(t *testing.T) {
	fake := newImageSearx(t)
	fake.respond = func(query string, w http.ResponseWriter) {
		writeSearxImages(w, query, []map[string]any{
			searxImage("https://upload.wikimedia.org/kubernetes.svg", map[string]any{
				"url":           "https://commons.wikimedia.org/wiki/File:Kubernetes_logo.svg",
				"thumbnail_src": "https://encrypted-tbn0.gstatic.com/thumb",
				"title":         "File:Kubernetes logo.svg",
				"source":        "wikimedia.org",
				"resolution":    "3840×2160",
				"img_format":    "image/svg+xml",
			}),
			searxImage("https://img.example/gopher.png", map[string]any{
				"url":        "https://blog.golang.org/gopher",
				"title":      "The Go gopher",
				"resolution": "481 x 206",
				"img_format": "png",
			}),
			searxImage("https://img.example/rocket.jpg", map[string]any{
				"url":        "https://example.com/rocket",
				"resolution": "1024x768",
				"img_format": "image/jpeg",
			}),
		})
	}
	env := imagesTestEnv(t, fake, nil)
	res := env.post(t, "/images", map[string]any{"queries": []string{"kubernetes logo"}}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	out := decodeImages(t, res.body)
	if len(out.Queries) != 1 {
		t.Fatalf("query blocks = %d, want 1: %s", len(out.Queries), res.body)
	}
	block := out.Queries[0]
	if block.Query != "kubernetes logo" || block.Status != imageStatusSuccess {
		t.Fatalf("block = %+v", block)
	}
	if block.Error != nil {
		t.Fatalf("successful query carries an error: %q", *block.Error)
	}
	if out.Count != 3 || len(block.Images) != 3 {
		t.Fatalf("count = %d, images = %d, want 3/%3d (%s)", out.Count, len(block.Images), 3, res.body)
	}
	first, second, third := block.Images[0], block.Images[1], block.Images[2]
	if first.URL != "https://upload.wikimedia.org/kubernetes.svg" {
		t.Fatalf("img_src did not become url: %+v", first)
	}
	if first.Thumbnail != "https://encrypted-tbn0.gstatic.com/thumb" {
		t.Fatalf("thumbnail_src did not become thumbnail: %+v", first)
	}
	if first.SourceURL != "https://commons.wikimedia.org/wiki/File:Kubernetes_logo.svg" {
		t.Fatalf("url did not become source_url: %+v", first)
	}
	if first.Source != "wikimedia.org" || first.Title != "File:Kubernetes logo.svg" {
		t.Fatalf("source/title not mapped: %+v", first)
	}
	if first.Width != 3840 || first.Height != 2160 {
		t.Fatalf("typographic resolution not parsed: %+v", first)
	}
	if first.Format != "SVG" {
		t.Fatalf("image/svg+xml format = %q, want SVG", first.Format)
	}
	if second.Width != 481 || second.Height != 206 {
		t.Fatalf(`"481 x 206" not parsed: %+v`, second)
	}
	if second.Format != "PNG" {
		t.Fatalf("png format = %q, want PNG", second.Format)
	}
	if second.Thumbnail != "" {
		t.Fatalf("absent thumbnail_src must stay empty: %+v", second)
	}
	if third.Width != 1024 || third.Height != 768 || third.Format != "JPEG" {
		t.Fatalf(`"1024x768" / image/jpeg not parsed: %+v`, third)
	}
	if out.RequestID == "" || out.ResponseTime <= 0 {
		t.Fatalf("missing metadata: %+v", out)
	}
	// The provider query: the image category, JSON, and no general engines list.
	params := fake.only(t)
	if got := params.Get("categories"); got != "images" {
		t.Fatalf("categories = %q, want images (query: %s)", got, params.Encode())
	}
	if got := params.Get("format"); got != "json" {
		t.Fatalf("format = %q, want json", got)
	}
	if got := params.Get("engines"); got != "" {
		t.Fatalf("engines = %q, want empty: the general SEARCH_ENGINES list must not be sent", got)
	}
	if got := params.Get("time_range"); got != "" {
		t.Fatalf("time_range = %q, want empty when the request carries none", got)
	}
}

// TestImagesDedupesAndHonoursMaxImages covers the two order-sensitive rules:
// deduplicate on the image URL keeping the first occurrence, then cut to
// max_images.
func TestImagesDedupesAndHonoursMaxImages(t *testing.T) {
	fake := newImageSearx(t)
	fake.respond = func(query string, w http.ResponseWriter) {
		writeSearxImages(w, query, []map[string]any{
			searxImage("https://img.example/a.png", map[string]any{"title": "first a"}),
			searxImage("https://img.example/b.png", map[string]any{"title": "b"}),
			searxImage("https://img.example/a.png", map[string]any{"title": "duplicate a"}),
			searxImage("https://img.example/c.png", map[string]any{"title": "c"}),
			searxImage("https://img.example/c.png", map[string]any{"title": "duplicate c"}),
			searxImage("https://img.example/d.png", map[string]any{"title": "d"}),
		})
	}
	env := imagesTestEnv(t, fake, nil)
	res := env.post(t, "/images", map[string]any{"queries": []string{"gopher"}, "max_images": 3}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	out := decodeImages(t, res.body)
	images := out.Queries[0].Images
	if len(images) != 3 || out.Count != 3 {
		t.Fatalf("images = %d, count = %d, want 3 (body: %s)", len(images), out.Count, res.body)
	}
	var urls []string
	for _, img := range images {
		urls = append(urls, img.URL)
	}
	want := []string{"https://img.example/a.png", "https://img.example/b.png", "https://img.example/c.png"}
	if strings.Join(urls, ",") != strings.Join(want, ",") {
		t.Fatalf("urls = %v, want the first three distinct ones in order %v", urls, want)
	}
	if images[0].Title != "first a" {
		t.Fatalf("dedupe kept the wrong occurrence: %+v", images[0])
	}
}

// TestImagesSkipsRowsWithoutAnImageURL is the rule that keeps `url` non-empty: a
// row with no img_src is dropped, and a row with an image but no page URL is kept
// with source_url omitted.
func TestImagesSkipsRowsWithoutAnImageURL(t *testing.T) {
	fake := newImageSearx(t)
	fake.respond = func(query string, w http.ResponseWriter) {
		writeSearxImages(w, query, []map[string]any{
			searxImage("", map[string]any{"url": "https://example.com/page-only", "title": "no image"}),
			searxImage("https://img.example/nores.png", map[string]any{"resolution": "unknown", "img_format": ""}),
			searxImage("https://img.example/ok.png", map[string]any{"url": "https://example.com/ok"}),
		})
	}
	env := imagesTestEnv(t, fake, nil)
	res := env.post(t, "/images", map[string]any{"queries": "no image rows"}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	out := decodeImages(t, res.body)
	images := out.Queries[0].Images
	if len(images) != 2 {
		t.Fatalf("images = %d, want 2 (a row without img_src must be dropped): %s", len(images), res.body)
	}
	for _, img := range images {
		if img.URL == "" {
			t.Fatalf("empty image url in the response: %s", res.body)
		}
	}
	// Unknown resolution and unknown format are omitted, not reported as zero.
	var raw struct {
		Queries []struct {
			Images []map[string]any `json:"images"`
		} `json:"queries"`
	}
	if err := json.Unmarshal(res.body, &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	first := raw.Queries[0].Images[0]
	for _, key := range []string{"width", "height", "format", "source_url"} {
		if _, present := first[key]; present {
			t.Fatalf("%q must be omitted when unknown, got %v (body: %s)", key, first[key], res.body)
		}
	}
}

// TestImagesPartialFailureStays200: one query failing is a per-query status, not
// a failed call.
func TestImagesPartialFailureStays200(t *testing.T) {
	fake := newImageSearx(t)
	fake.respond = func(query string, w http.ResponseWriter) {
		if query == "broken query" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("engine exploded"))
			return
		}
		writeSearxImages(w, query, []map[string]any{
			searxImage("https://img.example/"+strings.ReplaceAll(query, " ", "-")+".png", nil),
		})
	}
	env := imagesTestEnv(t, fake, nil)
	res := env.post(t, "/images", map[string]any{"queries": []string{"gopher", "broken query"}}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d, want 200 for a partial failure: %s", res.status, res.body)
	}
	out := decodeImages(t, res.body)
	if len(out.Queries) != 2 {
		t.Fatalf("query blocks = %d, want 2: %s", len(out.Queries), res.body)
	}
	if out.Queries[0].Status != imageStatusSuccess || out.Queries[1].Status != imageStatusFailed {
		t.Fatalf("statuses = %q/%q, want success/failed", out.Queries[0].Status, out.Queries[1].Status)
	}
	if out.Queries[1].Error == nil || *out.Queries[1].Error == "" {
		t.Fatalf("failed query carries no error: %s", res.body)
	}
	// A block with no images must serialize an empty array, never null: a client
	// iterating `.images` should not need a nil check.
	var raw struct {
		Queries []struct {
			Images json.RawMessage `json:"images"`
		} `json:"queries"`
	}
	if err := json.Unmarshal(res.body, &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	if got := string(raw.Queries[1].Images); got != "[]" {
		t.Fatalf("failed query images = %s, want []", got)
	}
	if out.Count != 1 {
		t.Fatalf("count = %d, want the successful query's single image", out.Count)
	}
	// Query order is the caller's order, whatever order the fan-out finished in.
	if out.Queries[0].Query != "gopher" || out.Queries[1].Query != "broken query" {
		t.Fatalf("order not preserved: %+v", out.Queries)
	}
}

// TestImagesAllFailedIs502: with nothing to report but the upstream failure, the
// call itself fails, in the API's normal error envelope.
func TestImagesAllFailedIs502(t *testing.T) {
	fake := newImageSearx(t)
	fake.respond = func(_ string, w http.ResponseWriter) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("engine exploded"))
	}
	env := imagesTestEnv(t, fake, nil)
	res := env.post(t, "/images", map[string]any{
		"queries": []string{"one", "two"}, "session_id": "run-images-502",
	}, testKey)
	if res.status != http.StatusBadGateway {
		t.Fatalf("status %d, want 502: %s", res.status, res.body)
	}
	var body struct {
		Detail struct {
			Error     string `json:"error"`
			RequestID string `json:"request_id"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(res.body, &body); err != nil {
		t.Fatalf("decode error body: %v (%s)", err, res.body)
	}
	if !strings.Contains(body.Detail.Error, "every image query failed") {
		t.Fatalf("error = %q, want it to name the whole-call failure", body.Detail.Error)
	}
	if !strings.Contains(body.Detail.Error, "500") {
		t.Fatalf("error = %q, want the upstream status in the message", body.Detail.Error)
	}
	if body.Detail.RequestID == "" {
		t.Fatal("the error body lost the request id")
	}
	// A failed call is still joinable to the run that produced it.
	if got := res.header.Get("X-Session-Id"); got != "run-images-502" {
		t.Fatalf("X-Session-Id = %q on the 502", got)
	}
}

// TestImagesTimeoutIsPerQuery: a query that runs past its budget is a `timeout`
// block, and a call where every query timed out is still a 200 - the caller asked
// for an answer inside a budget, and the budget was the answer.
func TestImagesTimeoutIsPerQuery(t *testing.T) {
	fake := newImageSearx(t)
	fake.respond = func(query string, w http.ResponseWriter) {
		if query == "slow query" {
			time.Sleep(2 * time.Second)
			return
		}
		writeSearxImages(w, query, []map[string]any{
			searxImage("https://img.example/fast.png", nil),
		})
	}
	// A short request deadline is what the per-query budget is derived from, so a
	// timeout is reachable in a test without waiting for the real ceiling.
	env := imagesTestEnv(t, fake, map[string]string{"REQUEST_DEADLINE": "400ms"})
	res := env.post(t, "/images", map[string]any{"queries": []string{"fast query", "slow query"}}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d, want 200 for a timeout: %s", res.status, res.body)
	}
	out := decodeImages(t, res.body)
	if out.Queries[0].Status != imageStatusSuccess {
		t.Fatalf("fast query status = %q", out.Queries[0].Status)
	}
	if out.Queries[1].Status != imageStatusTimeout {
		t.Fatalf("slow query status = %q, want timeout (%s)", out.Queries[1].Status, res.body)
	}
	if out.Queries[1].Error == nil || *out.Queries[1].Error != "request timed out" {
		t.Fatalf("timeout error = %v, want a stable message", out.Queries[1].Error)
	}
	if len(out.Queries[1].Images) != 0 || out.Count != 1 {
		t.Fatalf("timeout block images = %d, count = %d", len(out.Queries[1].Images), out.Count)
	}

	// Every query timing out is still not a 502.
	allSlow := newImageSearx(t)
	allSlow.respond = func(_ string, w http.ResponseWriter) { time.Sleep(2 * time.Second) }
	slowEnv := imagesTestEnv(t, allSlow, map[string]string{"REQUEST_DEADLINE": "400ms"})
	slow := slowEnv.post(t, "/images", map[string]any{"queries": []string{"a", "b"}}, testKey)
	if slow.status != http.StatusOK {
		t.Fatalf("all-timeout status %d, want 200: %s", slow.status, slow.body)
	}
	slowOut := decodeImages(t, slow.body)
	for _, block := range slowOut.Queries {
		if block.Status != imageStatusTimeout {
			t.Fatalf("status = %q, want timeout: %s", block.Status, slow.body)
		}
	}
	if slowOut.Count != 0 {
		t.Fatalf("count = %d, want 0", slowOut.Count)
	}
}

// TestImagesConcurrencyIsBounded: ten queries must not arrive at SearXNG as ten
// simultaneous requests.
func TestImagesConcurrencyIsBounded(t *testing.T) {
	fake := newImageSearx(t)
	fake.respond = func(query string, w http.ResponseWriter) {
		time.Sleep(40 * time.Millisecond)
		writeSearxImages(w, query, []map[string]any{searxImage("https://img.example/"+query+".png", nil)})
	}
	queries := []string{"q1", "q2", "q3", "q4", "q5", "q6", "q7", "q8", "q9", "q10"}
	env := imagesTestEnv(t, fake, nil)
	res := env.post(t, "/images", map[string]any{"queries": queries}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	out := decodeImages(t, res.body)
	if out.Count != len(queries) {
		t.Fatalf("count = %d, want one image per query (%d)", out.Count, len(queries))
	}
	for _, query := range queries {
		if got := len(fake.forQuery(query)); got != 1 {
			t.Fatalf("%s was queried %d times, want exactly 1", query, got)
		}
	}
	if peak := fake.peakInflight(); peak > imagesConcurrency {
		t.Fatalf("%d SearXNG requests were open at once, want at most %d", peak, imagesConcurrency)
	}
}

// TestImagesTimeRangeAndDays pins the mapping onto the news helper, including
// that an explicit time_range wins over days.
func TestImagesTimeRangeAndDays(t *testing.T) {
	cases := []struct {
		name  string
		body  map[string]any
		want  string
		notes string
	}{
		{name: "explicit week", body: map[string]any{"time_range": "week"}, want: "week"},
		{name: "alias y", body: map[string]any{"time_range": "y"}, want: "year"},
		{name: "days 1", body: map[string]any{"days": 1}, want: "day"},
		{name: "days 3 rounds up to week", body: map[string]any{"days": 3}, want: "week"},
		{name: "days 20 rounds up to month", body: map[string]any{"days": 20}, want: "month"},
		{name: "days 200 rounds up to year", body: map[string]any{"days": 200}, want: "year"},
		{name: "days beyond a year is unbounded", body: map[string]any{"days": 400}, want: ""},
		{name: "time_range beats days", body: map[string]any{"time_range": "day", "days": 30}, want: "day"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newImageSearx(t)
			env := imagesTestEnv(t, fake, nil)
			payload := map[string]any{"queries": []string{"gopher"}}
			for k, v := range tc.body {
				payload[k] = v
			}
			res := env.post(t, "/images", payload, testKey)
			if res.status != http.StatusOK {
				t.Fatalf("status %d: %s", res.status, res.body)
			}
			if got := fake.only(t).Get("time_range"); got != tc.want {
				t.Fatalf("provider time_range = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestImagesValidation: the limits an agent hits first are 400s with a message
// that says what to change.
func TestImagesValidation(t *testing.T) {
	long := strings.Repeat("x", imagesMaxQueryChars+1)
	tooMany := make([]string, imagesMaxQueries+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("q%d", i)
	}
	cases := []struct {
		name string
		body map[string]any
		want string
	}{
		{name: "queries missing", body: map[string]any{}, want: "queries is required"},
		{name: "queries empty", body: map[string]any{"queries": []string{}}, want: "queries is required"},
		{name: "empty element", body: map[string]any{"queries": []string{"ok", "   "}}, want: "queries[1] is empty"},
		{name: "too many", body: map[string]any{"queries": tooMany}, want: "at most 10 queries"},
		{name: "too long", body: map[string]any{"queries": []string{long}}, want: "512 characters"},
		{name: "max_images zero", body: map[string]any{"queries": []string{"a"}, "max_images": 0}, want: "max_images must be between 1 and 20"},
		{name: "max_images too large", body: map[string]any{"queries": []string{"a"}, "max_images": 21}, want: "max_images must be between 1 and 20"},
		{name: "bad time_range", body: map[string]any{"queries": []string{"a"}, "time_range": "decade"}, want: "time_range must be one of"},
		{name: "days zero", body: map[string]any{"queries": []string{"a"}, "days": 0}, want: "days must be between 1 and 3650"},
		{name: "days too large", body: map[string]any{"queries": []string{"a"}, "days": 3651}, want: "days must be between 1 and 3650"},
		{name: "bad session", body: map[string]any{"queries": []string{"a"}, "session_id": "run 1"}, want: "session_id may only contain"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newImageSearx(t)
			env := imagesTestEnv(t, fake, nil)
			res := env.post(t, "/images", tc.body, testKey)
			if res.status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", res.status, res.body)
			}
			var body struct {
				Detail struct {
					Error string `json:"error"`
				} `json:"detail"`
			}
			if err := json.Unmarshal(res.body, &body); err != nil {
				t.Fatalf("decode: %v (%s)", err, res.body)
			}
			if !strings.Contains(body.Detail.Error, tc.want) {
				t.Fatalf("error = %q, want it to contain %q", body.Detail.Error, tc.want)
			}
			if got := len(fake.requests()); got != 0 {
				t.Fatalf("a rejected request reached SearXNG %d times", got)
			}
		})
	}
}

// TestImagesAuth: the same credential rules as /search.
func TestImagesAuth(t *testing.T) {
	fake := newImageSearx(t)
	env := imagesTestEnv(t, fake, nil)
	res := env.post(t, "/images", map[string]any{"queries": []string{"gopher"}}, "")
	if res.status != http.StatusUnauthorized {
		t.Fatalf("no key status %d, want 401: %s", res.status, res.body)
	}
	res = env.post(t, "/images", map[string]any{"queries": []string{"gopher"}}, "wrong-key")
	if res.status != http.StatusUnauthorized {
		t.Fatalf("wrong key status %d, want 401: %s", res.status, res.body)
	}
	if got := len(fake.requests()); got != 0 {
		t.Fatalf("an unauthorised request reached SearXNG %d times", got)
	}
}

// TestImagesSession: body and header are both accepted, echoed in both
// directions, and two disagreeing values are refused.
func TestImagesSession(t *testing.T) {
	fake := newImageSearx(t)
	env := imagesTestEnv(t, fake, nil)

	res := env.post(t, "/images", map[string]any{"queries": []string{"gopher"}, "session_id": "run-2026-01-02:node-7"}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	out := decodeImages(t, res.body)
	if out.SessionID != "run-2026-01-02:node-7" {
		t.Fatalf("session_id = %q", out.SessionID)
	}
	if got := res.header.Get("X-Session-Id"); got != "run-2026-01-02:node-7" {
		t.Fatalf("X-Session-Id = %q", got)
	}

	// Header only.
	req, err := http.NewRequest(http.MethodPost, env.server.URL+"/images",
		strings.NewReader(`{"queries":["gopher"]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey)
	req.Header.Set("X-Session-Id", "header-run-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("header-only status %d: %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Session-Id"); got != "header-run-1" {
		t.Fatalf("header echo = %q", got)
	}
	var headerOnly ImageSearchResponse
	if err := json.Unmarshal(body, &headerOnly); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	if headerOnly.SessionID != "header-run-1" {
		t.Fatalf("body echo = %q", headerOnly.SessionID)
	}

	// Disagreement is a 400, not a silent choice.
	req, err = http.NewRequest(http.MethodPost, env.server.URL+"/images",
		strings.NewReader(`{"queries":["gopher"],"session_id":"body-run"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey)
	req.Header.Set("X-Session-Id", "header-run")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("disagreeing session status %d, want 400: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "disagree") {
		t.Fatalf("error = %s, want it to name the disagreement", body)
	}
	// A rejected session must not be echoed: the header is the reason the value
	// is validated at all.
	if got := resp.Header.Get("X-Session-Id"); got != "" {
		t.Fatalf("rejected session was echoed as %q", got)
	}
}

// TestImagesSingleQueryStringAlias: a bare string is one query, matching the
// leniency /extract's urls offer.
func TestImagesSingleQueryStringAlias(t *testing.T) {
	fake := newImageSearx(t)
	env := imagesTestEnv(t, fake, nil)
	res := env.post(t, "/images", map[string]any{"queries": "single query"}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	out := decodeImages(t, res.body)
	if len(out.Queries) != 1 || out.Queries[0].Query != "single query" {
		t.Fatalf("queries = %+v", out.Queries)
	}
}

// TestImagesRepeatedQueryKeepsBothBlocks: the response echoes every query once,
// in the order sent, including a repeated one - the caller asked twice, so it
// gets two blocks.
func TestImagesRepeatedQueryKeepsBothBlocks(t *testing.T) {
	fake := newImageSearx(t)
	env := imagesTestEnv(t, fake, nil)
	res := env.post(t, "/images", map[string]any{"queries": []string{"gopher", "gopher"}}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	out := decodeImages(t, res.body)
	if len(out.Queries) != 2 {
		t.Fatalf("query blocks = %d, want 2", len(out.Queries))
	}
	if out.Count != 2 {
		t.Fatalf("count = %d, want 2", out.Count)
	}
	for i, block := range out.Queries {
		if block.Query != "gopher" {
			t.Fatalf("block %d query = %q", i, block.Query)
		}
	}
}
