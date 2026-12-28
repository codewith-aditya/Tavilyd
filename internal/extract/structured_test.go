package extract

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/astralabs/tavilyd/internal/llm"
)

// fixtureHTML is a small article page carrying the metadata the deterministic
// path reads: JSON-LD, OpenGraph, a byline, a description and two links.
const fixtureHTML = `<!doctype html>
<html lang="en-US">
<head>
  <meta charset="utf-8">
  <title>Vector search at scale - Example Engineering</title>
  <meta name="description" content="How we cut p99 latency on a billion-vector index.">
  <meta property="og:site_name" content="Example Engineering">
  <meta property="og:title" content="Vector search at scale">
  <meta property="article:published_time" content="2024-03-11T09:30:00Z">
  <meta name="author" content="Dana Kim">
  <script type="application/ld+json">
  {"@context":"https://schema.org","@type":"BlogPosting","headline":"Vector search at scale","author":{"@type":"Person","name":"Priya Raman"},"datePublished":"2024-03-11T09:30:00Z","publisher":{"@type":"Organization","name":"Example Engineering"}}
  </script>
</head>
<body>
<article>
<h1>Vector search at scale</h1>
<p>We rebuilt the index around HNSW and sharded the routing layer so each query touches two shards instead of eleven. The graph lives in memory, the vectors are quantised to eight bits, and the reranker sees a shortlist of two hundred candidates. The result was a p99 of 38 milliseconds at fourteen thousand queries per second on commodity hardware.</p>
<p>Details are in <a href="/benchmarks/hnsw">our HNSW benchmark</a> and the <a href="https://faiss.ai/">faiss documentation</a>. Jump to <a href="#top">the top</a>.</p>
</article>
</body>
</html>`

func fixtureDoc(t *testing.T) StructuredDoc {
	t.Helper()
	cleaner := NewCleaner(CleanConfig{Enabled: true, MaxTokenChars: 2000, LinkDensity: 0.5, MinAlpha: 0.4})
	art, err := ParseHTML([]byte(fixtureHTML), "https://example.com/blog/vector-search", "text/html; charset=utf-8",
		ParseOptions{Format: "markdown", Cleaner: cleaner})
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	return StructuredDoc{
		URL:           "https://example.com/blog/vector-search",
		Title:         art.Title,
		Description:   art.Excerpt,
		Author:        art.Byline,
		PublishedDate: art.PublishedDate,
		Language:      art.Language,
		SiteName:      art.SiteName,
		Text:          art.Text,
		Markdown:      art.Markdown,
		Links:         art.Links,
	}
}

// articleSchema is the schema used by several tests: seven fillable fields plus
// two the deterministic table cannot know.
const articleSchema = `{
  "type": "object",
  "properties": {
    "title": {"type": "string"},
    "url": {"type": "string"},
    "description": {"type": "string"},
    "author": {"type": "string"},
    "published_date": {"type": "string"},
    "site_name": {"type": "string"},
    "language": {"type": "string"},
    "word_count": {"type": "integer"},
    "links": {"type": "array", "items": {"type": "string"}}
  },
  "required": ["title", "url"]
}`

func mustSchema(t *testing.T, raw string) *StructuredSchema {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	s, err := ParseSchema(m)
	if err != nil {
		t.Fatalf("ParseSchema: %v", err)
	}
	return s
}

func TestParseSchemaRejects(t *testing.T) {
	tooMany := map[string]any{"type": "object", "properties": map[string]any{}}
	props := tooMany["properties"].(map[string]any)
	for i := 0; i < MaxSchemaProperties+1; i++ {
		props["p"+string(rune('a'+i%26))+string(rune('a'+i/26))] = map[string]any{"type": "string"}
	}
	big := map[string]any{"type": "object", "properties": map[string]any{}}
	bigProps := big["properties"].(map[string]any)
	for i := 0; i < 20; i++ {
		bigProps["field"+string(rune('a'+i))] = map[string]any{"type": "string", "description": strings.Repeat("x", 500)}
	}

	cases := map[string]struct {
		schema map[string]any
		want   string
	}{
		"missing":           {schema: nil, want: "json_schema is required"},
		"empty":             {schema: map[string]any{}, want: "json_schema is required"},
		"not object":        {schema: map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, want: `type must be "object"`},
		"no type":           {schema: map[string]any{"properties": map[string]any{"a": map[string]any{"type": "string"}}}, want: `type must be "object"`},
		"no properties":     {schema: map[string]any{"type": "object"}, want: "properties is required"},
		"empty properties":  {schema: map[string]any{"type": "object", "properties": map[string]any{}}, want: "at least one property"},
		"ref":               {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"$ref": "#/$defs/a"}}}, want: "$ref is not supported"},
		"oneOf":             {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"oneOf": []any{map[string]any{"type": "string"}}}}}, want: "oneOf is not supported"},
		"anyOf":             {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"anyOf": []any{map[string]any{"type": "string"}}}}}, want: "anyOf is not supported"},
		"too many":          {schema: tooMany, want: "the limit is 32"},
		"too large":         {schema: big, want: "the limit is 8192"},
		"bad required":      {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}, "required": []any{"b"}}, want: `required names "b"`},
		"required not list": {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}, "required": "a"}, want: "required must be an array"},
		"required non name": {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}, "required": []any{7}}, want: "required must contain property names"},
		"missing type":      {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{}}}, want: "type is required"},
		"bad type":          {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "date"}}}, want: `"date" is not supported`},
		"type union":        {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": []any{"string", "null"}}}}, want: "type must be a single string"},
		"two levels": {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{
			"type": "object", "properties": map[string]any{"b": map[string]any{
				"type": "object", "properties": map[string]any{"c": map[string]any{"type": "string"}},
			}},
		}}}, want: "one level of object/array nesting"},
		"array without items": {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "array"}}}, want: "items must be one object schema"},
		"enum wrong type":     {schema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "boolean", "enum": []any{true}}}}, want: "enum is only supported"},
	}
	for name, tc := range cases {
		_, err := ParseSchema(tc.schema)
		if err == nil {
			t.Errorf("%s: expected an error", name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not contain %q", name, err, tc.want)
		}
	}
}

func TestParseSchemaAccepts(t *testing.T) {
	schema := mustSchema(t, `{
	  "type": "object",
	  "properties": {
	    "name": {"type": "string", "description": "ignored decoration"},
	    "price": {"type": "number"},
	    "stock": {"type": "integer"},
	    "active": {"type": "boolean"},
	    "kind": {"type": "string", "enum": ["news", "blog"]},
	    "tags": {"type": "array", "items": {"type": "string"}},
	    "author": {"type": "object", "properties": {"name": {"type": "string"}}, "required": ["name"]}
	  },
	  "required": ["name"]
	}`)
	if got := len(schema.fields); got != 7 {
		t.Fatalf("fields = %d, want 7", got)
	}
	if len(schema.required) != 1 || schema.required[0] != "name" {
		t.Fatalf("required = %v", schema.required)
	}
}

func TestStructuredSchemaNormalize(t *testing.T) {
	schema := mustSchema(t, `{
	  "type": "object",
	  "properties": {
	    "title": {"type": "string"},
	    "stars": {"type": "integer"},
	    "tags": {"type": "array", "items": {"type": "string"}},
	    "meta": {"type": "object", "properties": {"lang": {"type": "string"}}, "required": ["lang"]},
	    "kind": {"type": "string", "enum": ["news", "blog"]}
	  },
	  "required": ["title"]
	}`)

	t.Run("drops unknown keys and fills nulls", func(t *testing.T) {
		out, err := schema.Normalize(map[string]any{"title": "Hi", "extra": "dropped"})
		if err != nil {
			t.Fatalf("normalize: %v", err)
		}
		if _, ok := out["extra"]; ok {
			t.Fatal("unknown key survived")
		}
		for _, name := range []string{"title", "stars", "tags", "meta", "kind"} {
			if _, ok := out[name]; !ok {
				t.Fatalf("%q missing from the object", name)
			}
		}
		if out["stars"] != nil || out["meta"] != nil {
			t.Fatalf("unknown values must be null: %v", out)
		}
	})

	t.Run("rejects wrong types", func(t *testing.T) {
		cases := map[string]map[string]any{
			"string for integer": {"title": "Hi", "stars": "many"},
			"number for string":  {"title": 42},
			"object for array":   {"title": "Hi", "tags": map[string]any{"a": "b"}},
			"nested type":        {"title": "Hi", "meta": map[string]any{"lang": 7}},
			"nested required":    {"title": "Hi", "meta": map[string]any{}},
			"enum":               {"title": "Hi", "kind": "video"},
			"array item type":    {"title": "Hi", "tags": []any{"ok", 7}},
		}
		for name, obj := range cases {
			if _, err := schema.Normalize(obj); err == nil {
				t.Errorf("%s: expected a validation error", name)
			}
		}
	})

	t.Run("nested unknown keys dropped", func(t *testing.T) {
		out, err := schema.Normalize(map[string]any{
			"title": "Hi",
			"meta":  map[string]any{"lang": "en", "extra": "dropped"},
			"tags":  []any{"a"},
		})
		if err != nil {
			t.Fatalf("normalize: %v", err)
		}
		meta, ok := out["meta"].(map[string]any)
		if !ok {
			t.Fatalf("meta = %v", out["meta"])
		}
		if _, exists := meta["extra"]; exists {
			t.Fatalf("nested unknown key survived: %v", meta)
		}
		if meta["lang"] != "en" {
			t.Fatalf("nested value lost: %v", meta)
		}
	})

	t.Run("missing required", func(t *testing.T) {
		_, err := schema.Normalize(map[string]any{"title": nil})
		if err == nil || !strings.Contains(err.Error(), `missing required property "title"`) {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("fractional integer", func(t *testing.T) {
		if _, err := schema.Normalize(map[string]any{"title": "Hi", "stars": 1.5}); err == nil {
			t.Fatal("expected a validation error for 1.5 as integer")
		}
	})
}

func TestDeterministicExtractionFromHTML(t *testing.T) {
	doc := fixtureDoc(t)
	schema := mustSchema(t, articleSchema)
	extractor := NewStructuredExtractor(StructuredConfig{}) // no model configured
	if got := extractor.Mode(); got != ModeDeterministic {
		t.Fatalf("mode = %q, want deterministic", got)
	}

	got, mode := extractor.Extract(context.Background(), doc, schema, "")
	if mode != ModeDeterministic {
		t.Fatalf("mode = %q", mode)
	}
	if got["title"] != "Vector search at scale" {
		t.Errorf("title = %v", got["title"])
	}
	if got["description"] != "How we cut p99 latency on a billion-vector index." {
		t.Errorf("description = %v", got["description"])
	}
	if got["author"] != "Dana Kim" {
		t.Errorf("author = %v", got["author"])
	}
	if got["published_date"] != "2024-03-11T09:30:00Z" {
		t.Errorf("published_date = %v", got["published_date"])
	}
	if got["site_name"] != "Example Engineering" {
		t.Errorf("site_name = %v", got["site_name"])
	}
	if got["language"] != "en-US" {
		t.Errorf("language = %v", got["language"])
	}
	if got["url"] != doc.URL {
		t.Errorf("url = %v", got["url"])
	}
	words, ok := got["word_count"].(float64)
	if !ok || words < 20 {
		t.Errorf("word_count = %v (%T)", got["word_count"], got["word_count"])
	}
	links, ok := got["links"].([]any)
	if !ok || len(links) != 2 {
		t.Fatalf("links = %v", got["links"])
	}
	if links[0] != "https://example.com/benchmarks/hnsw" {
		t.Errorf("relative link not resolved: %v", links[0])
	}
	if links[1] != "https://faiss.ai/" {
		t.Errorf("absolute link = %v", links[1])
	}
}

func TestDeterministicUnknownPropertiesAreNull(t *testing.T) {
	doc := fixtureDoc(t)
	schema := mustSchema(t, `{
	  "type": "object",
	  "properties": {
	    "title": {"type": "string"},
	    "ticker": {"type": "string"},
	    "summary": {"type": "string"},
	    "company": {"type": "object", "properties": {"name": {"type": "string"}}},
	    "accredited": {"type": "boolean"}
	  }
	}`)
	got, _ := NewStructuredExtractor(StructuredConfig{}).Extract(context.Background(), doc, schema, "")
	if got["title"] == nil {
		t.Fatal("title should be filled")
	}
	for _, name := range []string{"ticker", "company", "accredited"} {
		value, present := got[name]
		if !present {
			t.Fatalf("%q missing: every property must be present", name)
		}
		if value != nil {
			t.Errorf("%q = %v, want null", name, value)
		}
	}
	summary, _ := got["summary"].(string)
	if summary == "" || len([]rune(summary)) > summaryChars+3 {
		t.Fatalf("summary = %q", summary)
	}
}

func TestDeterministicTypeMismatchIsNull(t *testing.T) {
	doc := StructuredDoc{Title: "A page"}
	schema := mustSchema(t, `{"type": "object", "properties": {"title": {"type": "integer"}}}`)
	got, _ := NewStructuredExtractor(StructuredConfig{}).Extract(context.Background(), doc, schema, "")
	if got["title"] != nil {
		t.Fatalf("title = %v, want null: the declared type cannot hold a string", got["title"])
	}
}

func TestDeterministicHonoursEnum(t *testing.T) {
	doc := StructuredDoc{Language: "en-US"}
	schema := mustSchema(t, `{"type": "object", "properties": {"language": {"type": "string", "enum": ["de", "fr"]}}}`)
	got, _ := NewStructuredExtractor(StructuredConfig{}).Extract(context.Background(), doc, schema, "")
	if got["language"] != nil {
		t.Fatalf("language = %v, want null: the page value is not in the enum", got["language"])
	}
}

// fakeLLM answers with the queued contents and records the prompts it received.
type fakeLLM struct {
	answers []string
	errs    []error
	calls   int
	prompts []string
}

func (f *fakeLLM) Chat(_ context.Context, messages []llm.Message, _ llm.Options) (string, int, error) {
	f.calls++
	if len(messages) > 0 {
		f.prompts = append(f.prompts, messages[len(messages)-1].Content)
	}
	idx := f.calls - 1
	if idx < len(f.errs) && f.errs[idx] != nil {
		return "", 0, f.errs[idx]
	}
	if idx >= len(f.answers) {
		return "", 0, errors.New("no answer queued")
	}
	return f.answers[idx], 0, nil
}

func TestStructuredExtractorLLMPath(t *testing.T) {
	schema := mustSchema(t, articleSchema)
	doc := fixtureDoc(t)
	fake := &fakeLLM{answers: []string{`{"title":"Vector search","url":"https://example.com/blog/vector-search","word_count":61,"extra":"dropped"}`}}
	extractor := NewStructuredExtractor(StructuredConfig{Client: fake, APIKey: "k", MaxChars: 2000})
	if got := extractor.Mode(); got != ModeLLM {
		t.Fatalf("mode = %q, want llm", got)
	}

	got, mode := extractor.Extract(context.Background(), doc, schema, "prefer the benchmark number")
	if mode != ModeLLM {
		t.Fatalf("mode = %q", mode)
	}
	if fake.calls != 1 {
		t.Fatalf("calls = %d, want 1", fake.calls)
	}
	if got["title"] != "Vector search" {
		t.Errorf("title = %v", got["title"])
	}
	if _, ok := got["extra"]; ok {
		t.Error("unknown key survived the projection")
	}
	if got["author"] != nil {
		t.Errorf("author = %v, want null: the model said nothing about it", got["author"])
	}
	if !strings.Contains(fake.prompts[0], "prefer the benchmark number") {
		t.Error("extract_prompt missing from the user message")
	}
	if !strings.Contains(fake.prompts[0], "Page URL: https://example.com/blog/vector-search") {
		t.Error("page URL missing from the user message")
	}
}

func TestStructuredExtractorRetriesThenSucceeds(t *testing.T) {
	schema := mustSchema(t, `{"type": "object", "properties": {"title": {"type": "string"}}}`)
	fake := &fakeLLM{answers: []string{"Sure! Here is the title: Vector search", `{"title":"Vector search"}`}}
	extractor := NewStructuredExtractor(StructuredConfig{Client: fake, APIKey: "k"})
	got, mode := extractor.Extract(context.Background(), StructuredDoc{URL: "https://example.com/a"}, schema, "")
	if mode != ModeLLM {
		t.Fatalf("mode = %q, want llm after the retry", mode)
	}
	if fake.calls != 2 {
		t.Fatalf("calls = %d, want 2", fake.calls)
	}
	if got["title"] != "Vector search" {
		t.Fatalf("title = %v", got["title"])
	}
}

func TestStructuredExtractorFallsBack(t *testing.T) {
	schema := mustSchema(t, `{"type": "object", "properties": {"title": {"type": "string"}, "author": {"type": "string"}}}`)
	doc := StructuredDoc{URL: "https://example.com/a", Title: "Local title", Author: "Dana Kim"}

	cases := map[string]*fakeLLM{
		"never valid json": {answers: []string{"not json at all", "still not json"}},
		"wrong types":      {answers: []string{`{"title": 42}`, `{"title": 43}`}},
		"transport error":  {errs: []error{errors.New("dial tcp: refused")}},
	}
	for name, fake := range cases {
		got, mode := NewStructuredExtractor(StructuredConfig{Client: fake, APIKey: "k"}).Extract(context.Background(), doc, schema, "")
		if mode != ModeDeterministic {
			t.Errorf("%s: mode = %q, want deterministic", name, mode)
		}
		if got["title"] != "Local title" || got["author"] != "Dana Kim" {
			t.Errorf("%s: fallback object = %v", name, got)
		}
	}
}

func TestStructuredExtractorWithoutKeyUsesDeterministic(t *testing.T) {
	fake := &fakeLLM{answers: []string{`{"title":"from model"}`}}
	extractor := NewStructuredExtractor(StructuredConfig{Client: fake})
	if extractor.Mode() != ModeDeterministic {
		t.Fatalf("mode = %q: a client without a key must not be used", extractor.Mode())
	}
	schema := mustSchema(t, `{"type": "object", "properties": {"title": {"type": "string"}}}`)
	got, _ := extractor.Extract(context.Background(), StructuredDoc{Title: "from page"}, schema, "")
	if got["title"] != "from page" || fake.calls != 0 {
		t.Fatalf("title = %v, calls = %d", got["title"], fake.calls)
	}
}

func TestMarkdownLinks(t *testing.T) {
	md := "See [a](/one) and [b](https://x.test/two) and ![img](/pic.png) and [a again](/one)."
	got := markdownLinks(md, "https://example.com/blog/post", 20)
	want := []any{"https://example.com/one", "https://x.test/two"}
	if len(got) != len(want) {
		t.Fatalf("links = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("link %d = %v, want %v", i, got[i], want[i])
		}
	}
	many := strings.Repeat("[x](/p) ", 2) + strings.Join(linkFixture(30), " ")
	if got := markdownLinks(many, "https://example.com/", 20); len(got) != 20 {
		t.Fatalf("cap not applied: %d links", len(got))
	}
}

func linkFixture(n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, "[l](/p"+string(rune('a'+i))+")")
	}
	return out
}

func TestSummarize(t *testing.T) {
	short := "one two three"
	if got := summarize(short, 240); got != short {
		t.Fatalf("short summary = %q", got)
	}
	long := strings.Repeat("word ", 100)
	got := summarize(long, 240)
	if len([]rune(got)) > 244 {
		t.Fatalf("summary too long: %d runes", len([]rune(got)))
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("truncated summary must be marked: %q", got)
	}
}

func TestStructuredExtractorNilSchema(t *testing.T) {
	got, mode := NewStructuredExtractor(StructuredConfig{}).Extract(context.Background(), StructuredDoc{}, nil, "")
	if got != nil || mode != ModeDeterministic {
		t.Fatalf("got %v mode %q", got, mode)
	}
}

func TestBuildStructuredPromptTruncates(t *testing.T) {
	schema := mustSchema(t, `{"type": "object", "properties": {"title": {"type": "string"}}}`)
	// "z" and "q" only appear in the page and the instruction, so counting them
	// measures the truncation and nothing in the schema.
	doc := StructuredDoc{URL: "https://example.com/", Markdown: strings.Repeat("z", MaxStructuredChars+500)}
	prompt := buildStructuredPrompt(doc, schema, strings.Repeat("q", MaxExtractPromptRunes+50), 2000)
	if got := strings.Count(prompt, "z"); got != 2000 {
		t.Fatalf("page body not truncated: %d chars", got)
	}
	if got := strings.Count(prompt, "q"); got != MaxExtractPromptRunes {
		t.Fatalf("instruction not truncated: %d chars", got)
	}
}

func TestStructuredExtractorLogsNothingWithoutLogger(t *testing.T) {
	// A nil logger must not panic on the fallback path.
	fake := &fakeLLM{answers: []string{"nope", "nope"}}
	schema := mustSchema(t, `{"type": "object", "properties": {"title": {"type": "string"}}}`)
	if _, mode := NewStructuredExtractor(StructuredConfig{Client: fake, APIKey: "k"}).Extract(
		context.Background(), StructuredDoc{Title: "t"}, schema, ""); mode != ModeDeterministic {
		t.Fatalf("mode = %q", mode)
	}
	// And a real logger receives the fallback line.
	var buf strings.Builder
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if _, mode := NewStructuredExtractor(StructuredConfig{Client: fake, APIKey: "k", Logger: logger}).Extract(
		context.Background(), StructuredDoc{Title: "t"}, schema, ""); mode != ModeDeterministic {
		t.Fatalf("mode = %q", mode)
	}
	if !strings.Contains(buf.String(), "deterministic table") {
		t.Fatalf("fallback not logged: %q", buf.String())
	}
}

func TestParseHTMLLanguage(t *testing.T) {
	cases := map[string]string{
		`<html lang="en-US"><body><p>x</p></body></html>`:                             "en-US",
		`<html lang="en_US"><body><p>x</p></body></html>`:                             "en-US",
		`<html><head><meta http-equiv="content-language" content="de"></head></html>`: "de",
		`<html><head><meta property="og:locale" content="pt_BR"></head></html>`:       "pt-BR",
		`<html><body><p>x</p></body></html>`:                                          "",
	}
	for htmlDoc, want := range cases {
		art, err := ParseHTML([]byte(htmlDoc), "https://example.com/", "text/html", ParseOptions{})
		if err != nil {
			t.Fatalf("%s: %v", htmlDoc, err)
		}
		if art.Language != want {
			t.Errorf("%s: language = %q, want %q", htmlDoc, art.Language, want)
		}
	}
}
