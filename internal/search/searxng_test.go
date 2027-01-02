package search

// The images category reuses the web-result object with different fields, so the
// two things worth testing here are that the wire names are decoded at all and
// that a row without a page URL survives when it still has an image URL.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/observability"
)

func TestParseResolution(t *testing.T) {
	cases := []struct {
		raw          string
		width, hight int
	}{
		{raw: "3840x2160", width: 3840, hight: 2160},
		{raw: "3840×2160", width: 3840, hight: 2160},
		{raw: "481 x 206", width: 481, hight: 206},
		{raw: " 1024 X 768 ", width: 1024, hight: 768},
		{raw: "1x1", width: 1, hight: 1},
		{raw: "", width: 0, hight: 0},
		{raw: "unknown", width: 0, hight: 0},
		{raw: "1920", width: 0, hight: 0},
		{raw: "1920x", width: 0, hight: 0},
		{raw: "x1080", width: 0, hight: 0},
		{raw: "0x0", width: 0, hight: 0},
		{raw: "-10x20", width: 0, hight: 0},
		{raw: "wide x tall", width: 0, hight: 0},
	}
	for _, tc := range cases {
		w, h := ParseResolution(tc.raw)
		if w != tc.width || h != tc.hight {
			t.Fatalf("ParseResolution(%q) = %dx%d, want %dx%d", tc.raw, w, h, tc.width, tc.hight)
		}
	}
}

func searchTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	cfg, err := config.LoadFrom(func(k string) string {
		if k == "SEARXNG_URL" {
			return baseURL
		}
		return ""
	})
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return NewClient(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), observability.NewMetrics())
}

// TestSearchDecodesImageResults covers the field names the images category emits
// instead of the web-result ones.
func TestSearchDecodesImageResults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.Unmarshal([]byte(`{
			"query": "gopher",
			"results": [
				{
					"url": "https://example.com/page",
					"title": "The Go gopher",
					"img_src": "https://img.example/gopher.png",
					"thumbnail_src": "https://img.example/thumb.png",
					"resolution": "481 x 206",
					"img_format": "image/png",
					"source": "example.com",
					"engine": "bing images",
					"category": "images"
				},
				{
					"img_src": "https://img.example/no-page-url.png",
					"title": "image without a page URL"
				},
				{
					"title": "row with neither a page nor an image URL"
				},
				{
					"url": "https://example.com/page-only",
					"title": "web row: a page URL with no image field"
				}
			]
		}`), &payload); err != nil {
			t.Fatalf("payload: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer server.Close()

	client := searchTestClient(t, server.URL)
	got, err := client.Search(context.Background(), Query{Query: "gopher", Categories: "images"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("results = %d, want 3 (only the row with neither a page nor an image URL is dropped): %+v", len(got), got)
	}
	first := got[0]
	if first.ImgSrc != "https://img.example/gopher.png" {
		t.Fatalf("img_src = %q", first.ImgSrc)
	}
	if first.ThumbnailSrc != "https://img.example/thumb.png" {
		t.Fatalf("thumbnail_src = %q", first.ThumbnailSrc)
	}
	if first.Resolution != "481 x 206" || first.ImgFormat != "image/png" || first.Source != "example.com" {
		t.Fatalf("image fields not decoded: %+v", first)
	}
	if w, h := ParseResolution(first.Resolution); w != 481 || h != 206 {
		t.Fatalf("resolution = %dx%d", w, h)
	}
	// A row with an image but no page URL is usable: the image is the answer.
	if got[1].URL != "" || got[1].ImgSrc != "https://img.example/no-page-url.png" {
		t.Fatalf("image-only row = %+v", got[1])
	}
	// The reverse stays true for web results: a page URL with no image field is
	// still a result.
	if got[2].URL != "https://example.com/page-only" || got[2].ImgSrc != "" {
		t.Fatalf("page-only row = %+v", got[2])
	}
}
