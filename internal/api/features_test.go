package api

import (
	"net/url"
	"testing"
)

func TestSearchCategoryMapping(t *testing.T) {
	cases := map[string]string{
		"":        "general",
		"general": "general",
		"news":    "news",
		"finance": "news",
	}
	for topic, want := range cases {
		if got := searchCategory(topic); got != want {
			t.Fatalf("searchCategory(%q) = %q, want %q", topic, got, want)
		}
	}
}

func TestMaxAgeHoursValidation(t *testing.T) {
	ok := []int{-1, 0, 1, 720}
	for _, hours := range ok {
		hours := hours
		req := SearchRequest{Query: "x", MaxAgeHours: &hours}
		if _, err := req.Validate(); err != nil {
			t.Fatalf("max_age_hours=%d rejected: %v", hours, err)
		}
	}
	bad := []int{-2, 721}
	for _, hours := range bad {
		hours := hours
		req := SearchRequest{Query: "x", MaxAgeHours: &hours}
		if _, err := req.Validate(); err == nil {
			t.Fatalf("max_age_hours=%d accepted, want an error", hours)
		}
	}
}

func TestExtractChunkAndTimeoutLimits(t *testing.T) {
	urls := []string{"https://example.com"}
	for _, chunks := range []int{1, 3, 5} {
		chunks := chunks
		req := ExtractRequest{URLs: urls, ChunksPerSource: &chunks}
		if _, err := req.Validate(); err != nil {
			t.Fatalf("chunks=%d rejected: %v", chunks, err)
		}
	}
	for _, chunks := range []int{0, 6} {
		chunks := chunks
		req := ExtractRequest{URLs: urls, ChunksPerSource: &chunks}
		if _, err := req.Validate(); err == nil {
			t.Fatalf("chunks=%d accepted, want an error", chunks)
		}
	}
	for _, seconds := range []float64{1, 30, 60} {
		seconds := seconds
		req := ExtractRequest{URLs: urls, Timeout: &seconds}
		if _, err := req.Validate(); err != nil {
			t.Fatalf("timeout=%v rejected: %v", seconds, err)
		}
	}
	for _, seconds := range []float64{0.5, 61} {
		seconds := seconds
		req := ExtractRequest{URLs: urls, Timeout: &seconds}
		if _, err := req.Validate(); err == nil {
			t.Fatalf("timeout=%v accepted, want an error", seconds)
		}
	}
}

func TestResearchModelCitationAndSchemaValidation(t *testing.T) {
	for _, model := range []string{"", "mini", "pro", "auto"} {
		req := ResearchRequest{Input: "x", Model: model}
		if err := req.validate(); err != nil {
			t.Fatalf("model %q rejected: %v", model, err)
		}
	}
	if req := (ResearchRequest{Input: "x", Model: "turbo"}); req.validate() == nil {
		t.Fatal("model turbo accepted")
	}
	for _, format := range []string{"", "numbered", "mla", "apa", "chicago"} {
		req := ResearchRequest{Input: "x", CitationFormat: format}
		if err := req.validate(); err != nil {
			t.Fatalf("citation %q rejected: %v", format, err)
		}
	}
	if req := (ResearchRequest{Input: "x", CitationFormat: "harvard"}); req.validate() == nil {
		t.Fatal("citation harvard accepted")
	}
	ok := ResearchRequest{Input: "x", OutputSchema: map[string]any{
		"type": "object", "properties": map[string]any{"title": map[string]any{"type": "string"}},
	}}
	if err := ok.validate(); err != nil {
		t.Fatalf("valid output_schema rejected: %v", err)
	}
	bad := ResearchRequest{Input: "x", OutputSchema: map[string]any{"type": "object"}}
	if err := bad.validate(); err == nil {
		t.Fatal("output_schema without properties accepted")
	}
}

func TestCrawlFilters(t *testing.T) {
	base := mustURL(t, "https://docs.example.com/guide/start")
	o := &crawlOptions{
		allowExternal: false,
		selectPaths:   compileRegexes([]string{`^/guide/`}),
		excludePaths:  compileRegexes([]string{`/private/`}),
		selectDomains: compileRegexes([]string{`^docs\.example\.com$`}),
	}
	if !allowedLink("https://docs.example.com/guide/next", base, o) {
		t.Fatal("selected path on the base host rejected")
	}
	if allowedLink("https://docs.example.com/blog/post", base, o) {
		t.Fatal("path outside select_paths accepted")
	}
	if allowedLink("https://docs.example.com/guide/private/x", base, o) {
		t.Fatal("excluded path accepted")
	}
	if allowedLink("https://other.example.com/guide/x", base, o) {
		t.Fatal("external host accepted with allow_external=false")
	}
	o.allowExternal = true
	o.selectDomains = compileRegexes([]string{`example\.com$`})
	if !allowedLink("https://other.example.com/guide/x", base, o) {
		t.Fatal("external host rejected with allow_external=true and a matching select_domains")
	}
	o.excludeDomains = compileRegexes([]string{`^other\.`})
	if allowedLink("https://other.example.com/guide/x", base, o) {
		t.Fatal("excluded domain accepted")
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %s: %v", raw, err)
	}
	return u
}
