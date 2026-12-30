package index

import (
	"strings"
	"testing"
)

func TestTokenize(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{name: "empty", in: "", want: nil},
		{name: "only punctuation", in: "--- ... !!!", want: nil},
		{name: "lowercases", in: "Hello, World!", want: []string{"hello", "world"}},
		{name: "collapses whitespace", in: "  multiple \t\n spaces  ", want: []string{"multiple", "spaces"}},
		{name: "hyphens split", in: "state-of-the-art", want: []string{"state", "art"}},
		{name: "stopwords dropped", in: "The Quick Brown Fox", want: []string{"quick", "brown", "fox"}},
		{name: "digits kept", in: "top 1 result", want: []string{"top", "1", "result"}},
		{name: "letters and digits join", in: "go1.27", want: []string{"go1", "27"}},
		{name: "accents stay inside the term", in: "Café Naïve", want: []string{"café", "naïve"}},
		{name: "cyrillic", in: "Привет, МИР!", want: []string{"привет", "мир"}},
		{name: "cjk runs are one term", in: "搜索 引擎", want: []string{"搜索", "引擎"}},
		{name: "cjk without spaces", in: "搜索引擎", want: []string{"搜索引擎"}},
		{name: "apostrophe separates", in: "don't stop", want: []string{"don", "stop"}},
		{name: "single letters dropped", in: "a b c 12", want: []string{"12"}},
		{name: "overlong identifier dropped", in: strings.Repeat("z", maxTermRunes+1) + " needle", want: []string{"needle"}},
		{name: "underscores separate", in: "max_docs limit", want: []string{"max", "docs", "limit"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tokenize(tc.in)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("tokenize(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestAnalyzeCountsTermFrequency(t *testing.T) {
	got := analyze("search search engine Search")
	if got.tokens != 4 {
		t.Fatalf("tokens = %d, want 4", got.tokens)
	}
	if got.tf["search"] != 3 {
		t.Fatalf("tf[search] = %d, want 3 (case folded)", got.tf["search"])
	}
	if got.tf["engine"] != 1 {
		t.Fatalf("tf[engine] = %d, want 1", got.tf["engine"])
	}
}

func TestAnalyzeEmptyText(t *testing.T) {
	got := analyze("the of and")
	if got.tokens != 0 || len(got.tf) != 0 {
		t.Fatalf("analyze returned %+v for a stopword-only text", got)
	}
}
