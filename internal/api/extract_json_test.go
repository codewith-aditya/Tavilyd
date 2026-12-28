package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/astralabs/tavilyd/internal/extract"
)

// extractObjectSchema is the smallest schema a caller can send.
func extractObjectSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"title":  map[string]any{"type": "string"},
			"ticker": map[string]any{"type": "string"},
		},
		"required": []any{"title"},
	}
}

func TestExtractRequestJSONSchemaValidation(t *testing.T) {
	urls := StringList{"https://example.com/a"}
	tooMany := map[string]any{"type": "object", "properties": map[string]any{}}
	for i := 0; i < 33; i++ {
		tooMany["properties"].(map[string]any)[string(rune('a'+i%26))+string(rune('a'+i/26))] = map[string]any{"type": "string"}
	}

	cases := map[string]struct {
		req     ExtractRequest
		wantErr string
		wantFmt string
	}{
		"missing schema": {
			req:     ExtractRequest{URLs: urls, Format: "json"},
			wantErr: "json_schema is required",
		},
		"type not object": {
			req: ExtractRequest{URLs: urls, Format: "json", JSONSchema: map[string]any{
				"type": "array", "items": map[string]any{"type": "string"},
			}},
			wantErr: `type must be "object"`,
		},
		"ref rejected": {
			req: ExtractRequest{URLs: urls, Format: "json", JSONSchema: map[string]any{
				"type": "object", "properties": map[string]any{"a": map[string]any{"$ref": "#/$defs/a"}},
			}},
			wantErr: "$ref is not supported",
		},
		"too many properties": {
			req:     ExtractRequest{URLs: urls, Format: "json", JSONSchema: tooMany},
			wantErr: "the limit is 32",
		},
		"bad required": {
			req: ExtractRequest{URLs: urls, Format: "json", JSONSchema: map[string]any{
				"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}},
				"required": []any{"nope"},
			}},
			wantErr: `not in properties`,
		},
		"unknown format": {
			req:     ExtractRequest{URLs: urls, Format: "yaml"},
			wantErr: "format must be one of: markdown, text, json",
		},
		"json accepted": {
			req:     ExtractRequest{URLs: urls, Format: "json", JSONSchema: extractObjectSchema(), ExtractPrompt: "  prices in USD  "},
			wantFmt: "json",
		},
		"schema implies json": {
			req:     ExtractRequest{URLs: urls, JSONSchema: extractObjectSchema()},
			wantFmt: "json",
		},
		"markdown ignores schema": {
			req:     ExtractRequest{URLs: urls, Format: "markdown", JSONSchema: extractObjectSchema(), ExtractPrompt: "ignored"},
			wantFmt: "markdown",
		},
	}
	for name, tc := range cases {
		v, err := tc.req.Validate()
		if tc.wantErr != "" {
			if err == nil {
				t.Errorf("%s: expected an error", name)
				continue
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: error %q does not contain %q", name, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error: %v", name, err)
			continue
		}
		if v.Format != tc.wantFmt {
			t.Errorf("%s: format = %q, want %q", name, v.Format, tc.wantFmt)
		}
		if v.Format != "json" && v.Schema != nil {
			t.Errorf("%s: schema compiled for a non-json format", name)
		}
		if v.Format == "json" && v.Schema == nil {
			t.Errorf("%s: schema not compiled", name)
		}
		if name == "json accepted" && v.ExtractPrompt != "prices in USD" {
			t.Errorf("extract_prompt = %q, want trimmed", v.ExtractPrompt)
		}
	}
}

// fakeStructuredExtractor answers with canned values and records what it saw, so
// the handler can be tested without a live model.
type fakeStructuredExtractor struct {
	mu      sync.Mutex
	obj     map[string]any
	mode    string
	docs    []extract.StructuredDoc
	prompts []string
}

func (f *fakeStructuredExtractor) Extract(_ context.Context, doc extract.StructuredDoc, schema *extract.StructuredSchema, prompt string) (map[string]any, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.docs = append(f.docs, doc)
	f.prompts = append(f.prompts, prompt)
	// Project like the real extractor: only schema properties, null when unknown.
	out := schema.NullObject()
	for k, v := range f.obj {
		if _, ok := out[k]; ok {
			out[k] = v
		}
	}
	return out, f.mode
}

func (f *fakeStructuredExtractor) Mode() string { return f.mode }

func TestExtractJSONHandlerUsesInjectedExtractor(t *testing.T) {
	env := newTestEnv(t, nil)
	fake := &fakeStructuredExtractor{obj: map[string]any{"title": "Canned title", "unknown": "dropped"}, mode: extract.ModeLLM}
	env.srv.structured = fake

	res := env.post(t, "/extract", map[string]any{
		"urls": env.htmlURL[0], "format": "json", "json_schema": extractObjectSchema(),
		"extract_prompt": "use the headline",
	}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	if got := res.header.Get("X-Extract-Mode"); got != extract.ModeLLM {
		t.Fatalf("X-Extract-Mode = %q, want llm", got)
	}
	var out ExtractResponse
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, res.body)
	}
	if len(out.Results) != 1 {
		t.Fatalf("results = %d: %s", len(out.Results), res.body)
	}
	res0 := out.Results[0]
	if res0.URL != env.htmlURL[0] {
		t.Errorf("url = %q", res0.URL)
	}
	if res0.RawContent == "" {
		t.Error("raw_content must stay: format=json is additive")
	}
	if res0.JSON["title"] != "Canned title" {
		t.Errorf("json.title = %v", res0.JSON["title"])
	}
	if _, ok := res0.JSON["unknown"]; ok {
		t.Error("unknown property reached the response")
	}
	if ticker, ok := res0.JSON["ticker"]; !ok || ticker != nil {
		t.Errorf("ticker = %v (present %v), want null", ticker, ok)
	}
	if len(fake.docs) != 1 || fake.docs[0].URL != env.htmlURL[0] {
		t.Fatalf("extractor saw %+v", fake.docs)
	}
	if fake.prompts[0] != "use the headline" {
		t.Errorf("prompt = %q", fake.prompts[0])
	}
}

func TestExtractJSONHandlerDeterministic(t *testing.T) {
	env := newTestEnv(t, nil) // NewServer wires the deterministic table
	res := env.post(t, "/extract", map[string]any{
		"urls": env.htmlURL[0], "json_schema": extractObjectSchema(),
	}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	if got := res.header.Get("X-Extract-Mode"); got != extract.ModeDeterministic {
		t.Fatalf("X-Extract-Mode = %q, want deterministic", got)
	}
	var out ExtractResponse
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Results) != 1 {
		t.Fatalf("results = %d: %s", len(out.Results), res.body)
	}
	if out.Results[0].JSON["title"] != "Post 0" {
		t.Errorf("json.title = %v, want the page title", out.Results[0].JSON["title"])
	}
	if ticker, ok := out.Results[0].JSON["ticker"]; !ok || ticker != nil {
		t.Errorf("ticker = %v (present %v), want null", ticker, ok)
	}
}

func TestExtractMarkdownPathUnchanged(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/extract", map[string]any{"urls": env.htmlURL[0]}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	if got := res.header.Get("X-Extract-Mode"); got != "" {
		t.Fatalf("X-Extract-Mode = %q, want no header for markdown", got)
	}
	if strings.Contains(string(res.body), `"json"`) {
		t.Fatalf("markdown response must not carry a json field: %s", res.body)
	}
	var out ExtractResponse
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Results) != 1 || out.Results[0].RawContent == "" {
		t.Fatalf("unexpected body: %s", res.body)
	}
}

func TestExtractJSONHandlerRejectsBadSchema(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/extract", map[string]any{"urls": env.htmlURL[0], "format": "json"}, testKey)
	if res.status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", res.status, res.body)
	}
	var body struct {
		Detail struct {
			Error     string `json:"error"`
			RequestID string `json:"request_id"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(res.body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(body.Detail.Error, "json_schema") {
		t.Fatalf("error = %q", body.Detail.Error)
	}
	if body.Detail.RequestID == "" {
		t.Fatal("request_id missing from the error envelope")
	}
}

func TestExtractJSONFailedURLKeepsErrorAndNoObject(t *testing.T) {
	env := newTestEnv(t, nil)
	// 127.0.0.1:1 is in the SSRF allowlist of the test env but nothing listens.
	res := env.post(t, "/extract", map[string]any{
		"urls":   []string{"http://127.0.0.1:1/gone", env.htmlURL[0]},
		"format": "json", "json_schema": extractObjectSchema(),
	}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	var out ExtractResponse
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.FailedResults) != 1 || out.FailedResults[0].Error == "" {
		t.Fatalf("failed_results = %+v", out.FailedResults)
	}
	if len(out.Results) != 1 || out.Results[0].JSON == nil {
		t.Fatalf("results = %+v", out.Results)
	}
	if strings.Count(string(res.body), `"json":`) != 1 {
		t.Fatalf("a failed URL must not carry a json object: %s", res.body)
	}
}

func TestRequestExtractMode(t *testing.T) {
	llmOnly := &fakeStructuredExtractor{mode: extract.ModeLLM}
	cases := []struct {
		modes []string
		want  string
	}{
		{modes: []string{extract.ModeLLM, extract.ModeLLM}, want: extract.ModeLLM},
		{modes: []string{extract.ModeLLM, extract.ModeDeterministic}, want: extract.ModeDeterministic},
		{modes: []string{"", ""}, want: extract.ModeLLM},
	}
	for _, tc := range cases {
		if got := requestExtractMode(tc.modes, llmOnly); got != tc.want {
			t.Errorf("modes %v: got %q, want %q", tc.modes, got, tc.want)
		}
	}
}
