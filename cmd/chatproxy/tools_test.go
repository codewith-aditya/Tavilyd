package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newTestRunner(t *testing.T, tavilyURL string, budget int) *toolRunner {
	t.Helper()
	return &toolRunner{
		cfg: Config{
			TavilyURL:          tavilyURL,
			TavilyAPIKey:       testTavilyKey,
			ToolTimeout:        5 * time.Second,
			MaxUpstreamBytes:   1 << 20,
			MaxToolResultBytes: budget,
		},
		client: &http.Client{Timeout: 5 * time.Second},
		log:    slog.New(slog.DiscardHandler),
	}
}

func searchCall(arguments string) toolCall {
	return toolCall{
		ID:       "call_test",
		Type:     "function",
		Function: toolFunction{Name: toolSearch, Arguments: jsonString(arguments)},
	}
}

func namedCall(name, arguments string) toolCall {
	return toolCall{
		ID:       "call_" + name,
		Type:     "function",
		Function: toolFunction{Name: name, Arguments: jsonString(arguments)},
	}
}

func TestPlanToolsInjectsExactlyThree(t *testing.T) {
	t.Parallel()
	plan := planTools(nil)
	if len(plan.tools) != 3 {
		t.Fatalf("tools = %d, want 3", len(plan.tools))
	}
	for _, name := range gatewayToolNames {
		if !plan.gateway[name] {
			t.Errorf("%q is not owned by the gateway", name)
		}
	}
	// Each injected definition must be a valid function schema with the
	// documented parameters.
	for _, raw := range plan.tools {
		var def struct {
			Type     string `json:"type"`
			Function struct {
				Name       string `json:"name"`
				Parameters struct {
					Type       string                     `json:"type"`
					Properties map[string]json.RawMessage `json:"properties"`
					Required   []string                   `json:"required"`
				} `json:"parameters"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &def); err != nil {
			t.Fatalf("tool schema is not JSON: %v", err)
		}
		if def.Type != "function" {
			t.Errorf("%s: type = %q", def.Function.Name, def.Type)
		}
		if def.Function.Parameters.Type != "object" {
			t.Errorf("%s: parameters.type = %q", def.Function.Name, def.Function.Parameters.Type)
		}
		switch def.Function.Name {
		case toolSearch, toolNews:
			if _, ok := def.Function.Parameters.Properties["query"]; !ok {
				t.Errorf("%s: no query parameter", def.Function.Name)
			}
			if _, ok := def.Function.Parameters.Properties["max_results"]; !ok {
				t.Errorf("%s: no max_results parameter", def.Function.Name)
			}
			if len(def.Function.Parameters.Required) != 1 || def.Function.Parameters.Required[0] != "query" {
				t.Errorf("%s: required = %v, want [query]", def.Function.Name, def.Function.Parameters.Required)
			}
		case toolCrawl:
			if _, ok := def.Function.Parameters.Properties["url"]; !ok {
				t.Errorf("crawl: no url parameter")
			}
			if len(def.Function.Parameters.Required) != 1 || def.Function.Parameters.Required[0] != "url" {
				t.Errorf("crawl: required = %v, want [url]", def.Function.Parameters.Required)
			}
		default:
			t.Errorf("unexpected tool %q", def.Function.Name)
		}
	}
}

func TestParseSearchArgs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		raw       string
		wantErr   string
		wantMax   int
		wantQuery string
	}{
		{name: "defaults", raw: `{"query":"  go cancellation  "}`, wantMax: 5, wantQuery: "go cancellation"},
		{name: "explicit", raw: `{"query":"q","max_results":7}`, wantMax: 7, wantQuery: "q"},
		{name: "too many", raw: `{"query":"q","max_results":500}`, wantMax: 20, wantQuery: "q"},
		{name: "zero", raw: `{"query":"q","max_results":0}`, wantMax: 1, wantQuery: "q"},
		{name: "negative", raw: `{"query":"q","max_results":-3}`, wantMax: 1, wantQuery: "q"},
		{name: "missing query", raw: `{"max_results":3}`, wantErr: "query is required"},
		{name: "blank query", raw: `{"query":"   "}`, wantErr: "query is required"},
		{name: "not json", raw: `query=go`, wantErr: "not valid JSON"},
		{name: "long query clipped", raw: `{"query":"` + strings.Repeat("x", 500) + `"}`, wantMax: 5, wantQuery: strings.Repeat("x", 400)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args, err := parseSearchArgs(tc.raw)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want it to mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseSearchArgs: %v", err)
			}
			if args.MaxResults == nil || *args.MaxResults != tc.wantMax {
				t.Errorf("max_results = %v, want %d", args.MaxResults, tc.wantMax)
			}
			if args.Query != tc.wantQuery {
				t.Errorf("query = %q, want %q", args.Query, tc.wantQuery)
			}
		})
	}
}

func TestSearchToolShapesResults(t *testing.T) {
	t.Parallel()
	tavily := newFakeTavily(t)
	runner := newTestRunner(t, tavily.server.URL, 8192)

	result := runner.run(context.Background(), searchCall(`{"query":"go context","max_results":3}`), "session-1")
	if result.Failed {
		t.Fatalf("tool failed: %s", result.Content)
	}
	if result.CallID != "call_test" || result.Name != "search" {
		t.Errorf("result = %+v", result)
	}
	var payload searchToolResult
	if err := json.Unmarshal([]byte(result.Content), &payload); err != nil {
		t.Fatalf("tool content is not JSON: %v\n%s", err, result.Content)
	}
	if payload.Query != "go context" || payload.MaxResults != 3 || payload.Count != 1 || payload.Total != 1 {
		t.Errorf("payload = %+v", payload)
	}
	if len(payload.Results) != 1 || payload.Results[0].URL != "https://go.dev/doc/" {
		t.Errorf("results = %+v", payload.Results)
	}

	recorded := tavily.recorded()
	if len(recorded) != 1 || recorded[0].path != "/search" {
		t.Fatalf("tavilyd = %v", tavily.paths())
	}
	if recorded[0].body["session_id"] != "session-1" {
		t.Errorf("session_id = %v", recorded[0].body["session_id"])
	}
	if recorded[0].header.Get("Authorization") != "Bearer "+testTavilyKey {
		t.Errorf("tavilyd Authorization = %q", recorded[0].header.Get("Authorization"))
	}
	if recorded[0].header.Get("X-Session-Id") != "session-1" {
		t.Errorf("tavilyd X-Session-Id = %q", recorded[0].header.Get("X-Session-Id"))
	}
}

func TestNewsToolFallsBackToSearch(t *testing.T) {
	t.Parallel()
	tavily := newFakeTavily(t) // its /news answers 404, like today's tavilyd
	runner := newTestRunner(t, tavily.server.URL, 8192)

	result := runner.run(context.Background(), namedCall(toolNews, `{"query":"qwen4 shipped"}`), "")
	if result.Failed {
		t.Fatalf("news tool failed: %s", result.Content)
	}
	var payload searchToolResult
	if err := json.Unmarshal([]byte(result.Content), &payload); err != nil {
		t.Fatalf("tool content is not JSON: %v", err)
	}
	if payload.Count != 1 {
		t.Errorf("payload = %+v", payload)
	}
	if !strings.Contains(payload.Note, "topic=news") {
		t.Errorf("note = %q, want an explanation of the fallback", payload.Note)
	}
	paths := tavily.paths()
	if len(paths) != 2 || paths[0] != "/news" || paths[1] != "/search" {
		t.Fatalf("tavilyd calls = %v, want /news then /search", paths)
	}
	if tavily.recorded()[1].body["topic"] != "news" {
		t.Errorf("the fallback did not set topic=news")
	}
}

func TestNewsToolUsesTheEndpointWhenItExists(t *testing.T) {
	t.Parallel()
	tavily := newFakeTavily(t)
	tavily.on("/news", func(w http.ResponseWriter, body map[string]any) {
		writeTestJSON(w, http.StatusOK, map[string]any{
			"query": body["query"],
			"results": []any{map[string]any{
				"title":          "Qwen4 released",
				"url":            "https://example.com/qwen4",
				"content":        "Qwen4 is out.",
				"published_date": "2026-01-02",
			}},
		})
	})
	runner := newTestRunner(t, tavily.server.URL, 8192)

	result := runner.run(context.Background(), namedCall(toolNews, `{"query":"qwen4"}`), "")
	if result.Failed {
		t.Fatalf("news tool failed: %s", result.Content)
	}
	var payload searchToolResult
	if err := json.Unmarshal([]byte(result.Content), &payload); err != nil {
		t.Fatalf("tool content is not JSON: %v", err)
	}
	if payload.Note != "" {
		t.Errorf("note = %q, want none when /news answered", payload.Note)
	}
	if len(payload.Results) != 1 || payload.Results[0].PublishedDate != "2026-01-02" {
		t.Errorf("results = %+v", payload.Results)
	}
	if paths := tavily.paths(); len(paths) != 1 || paths[0] != "/news" {
		t.Errorf("tavilyd calls = %v, want only /news", paths)
	}
}

func TestCrawlToolShapesAndTruncates(t *testing.T) {
	t.Parallel()
	tavily := newFakeTavily(t)
	tavily.on("/crawl", func(w http.ResponseWriter, body map[string]any) {
		writeTestJSON(w, http.StatusOK, map[string]any{
			"results": []any{map[string]any{
				"url":         body["url"],
				"raw_content": strings.Repeat("page text ", 500),
			}},
		})
	})
	runner := newTestRunner(t, tavily.server.URL, 2048)

	result := runner.run(context.Background(), namedCall(toolCrawl, `{"url":"https://example.com/post"}`), "sess-crawl")
	if result.Failed {
		t.Fatalf("crawl failed: %s", result.Content)
	}
	if len(result.Content) > 2048 {
		t.Errorf("crawl result is %d bytes, want at most 2048", len(result.Content))
	}
	var payload crawlToolResult
	if err := json.Unmarshal([]byte(result.Content), &payload); err != nil {
		t.Fatalf("tool content is not JSON: %v", err)
	}
	if payload.URL != "https://example.com/post" {
		t.Errorf("url = %q", payload.URL)
	}
	if !payload.Truncated {
		t.Errorf("truncated = false, want true")
	}
	if !strings.Contains(payload.Content, "page text") {
		t.Errorf("content was lost: %q", payload.Content)
	}
	recorded := tavily.recorded()
	if len(recorded) != 1 || recorded[0].body["session_id"] != "sess-crawl" {
		t.Errorf("crawl request = %+v", recorded)
	}
}

func TestSearchToolTruncatesToBudget(t *testing.T) {
	t.Parallel()
	tavily := newFakeTavily(t)
	tavily.on("/search", func(w http.ResponseWriter, body map[string]any) {
		results := make([]any, 0, 10)
		for i := 0; i < 10; i++ {
			results = append(results, map[string]any{
				"title":   "result",
				"url":     "https://example.com/" + strconv.Itoa(i),
				"content": strings.Repeat("snippet ", 100),
			})
		}
		writeTestJSON(w, http.StatusOK, map[string]any{"results": results})
	})
	runner := newTestRunner(t, tavily.server.URL, 2048)

	result := runner.run(context.Background(), searchCall(`{"query":"many"}`), "")
	if result.Failed {
		t.Fatalf("search failed: %s", result.Content)
	}
	if len(result.Content) > 2048 {
		t.Fatalf("tool result is %d bytes, want at most 2048", len(result.Content))
	}
	var payload searchToolResult
	if err := json.Unmarshal([]byte(result.Content), &payload); err != nil {
		t.Fatalf("the truncated tool result is not JSON: %v", err)
	}
	if !payload.Truncated {
		t.Errorf("truncated = false, want true")
	}
	if payload.Count >= payload.Total {
		t.Errorf("count = %d, total = %d: results should have been dropped", payload.Count, payload.Total)
	}
	if payload.Count == 0 {
		t.Errorf("every result was dropped")
	}
}

func TestToolTransportErrorBecomesAToolResult(t *testing.T) {
	t.Parallel()
	tavily := newFakeTavily(t)
	runner := newTestRunner(t, tavily.server.URL, 8192)
	tavily.server.Close() // nothing is listening any more

	result := runner.run(context.Background(), searchCall(`{"query":"x"}`), "")
	if !result.Failed {
		t.Fatalf("expected a failure result, got %s", result.Content)
	}
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(result.Content), &payload); err != nil {
		t.Fatalf("failure is not JSON: %v", err)
	}
	if !strings.Contains(payload.Error, "search API request failed") {
		t.Errorf("error = %q", payload.Error)
	}
	if strings.Contains(payload.Error, testTavilyKey) {
		t.Errorf("the tool error leaked the tavilyd key")
	}
}

func TestToolTimeoutBecomesAToolResult(t *testing.T) {
	t.Parallel()
	tavily := newFakeTavily(t)
	tavily.on("/search", func(w http.ResponseWriter, body map[string]any) {
		time.Sleep(300 * time.Millisecond)
		writeTestJSON(w, http.StatusOK, map[string]any{"results": []any{}})
	})
	runner := newTestRunner(t, tavily.server.URL, 8192)
	runner.cfg.ToolTimeout = 50 * time.Millisecond

	started := time.Now()
	result := runner.run(context.Background(), searchCall(`{"query":"slow"}`), "")
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("the tool took %v, the timeout was not enforced", elapsed)
	}
	if !result.Failed {
		t.Fatalf("expected a timeout failure, got %s", result.Content)
	}
	if !strings.Contains(result.Content, "did not answer") {
		t.Errorf("content = %s", result.Content)
	}
}

func TestToolStatusErrorMentionsTheAPI(t *testing.T) {
	t.Parallel()
	tavily := newFakeTavily(t)
	tavily.on("/search", func(w http.ResponseWriter, body map[string]any) {
		writeTestJSON(w, http.StatusTooManyRequests, map[string]any{"detail": map[string]any{"error": "Rate limit exceeded"}})
	})
	runner := newTestRunner(t, tavily.server.URL, 8192)
	result := runner.run(context.Background(), searchCall(`{"query":"x"}`), "")
	if !result.Failed {
		t.Fatalf("expected a failure, got %s", result.Content)
	}
	if !strings.Contains(result.Content, "HTTP 429") || !strings.Contains(result.Content, "Rate limit exceeded") {
		t.Errorf("content = %s", result.Content)
	}
}

func TestUnknownToolNameIsReported(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(t, "http://127.0.0.1:1", 8192)
	result := runner.run(context.Background(), namedCall("nope", `{}`), "")
	if !result.Failed {
		t.Fatalf("an unknown tool was accepted: %s", result.Content)
	}
	if !strings.Contains(result.Content, "does not implement") {
		t.Errorf("content = %s", result.Content)
	}
}
