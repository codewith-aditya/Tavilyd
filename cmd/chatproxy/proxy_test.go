package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestNonStreamingSearchToolLoop(t *testing.T) {
	t.Parallel()
	g := newGateway(t, func(c *Config) { c.MaxRounds = 4 })

	final := completionBody("Cancellation propagates through the context tree.")
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round == 0 {
			return http.StatusOK, toolCallBody(testToolCall("call_search_1", "search", `{"query":"go context cancellation","max_results":3}`))
		}
		return http.StatusOK, final
	})

	session := "11111111-2222-4333-8444-555555555555"
	res := g.chat(t, map[string]any{
		"model":      "some-client-model",
		"session_id": session,
		"messages": []any{
			map[string]any{"role": "user", "content": "how does go cancellation work?"},
		},
	})

	if res.status != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", res.status, res.text())
	}
	if got := res.header.Get("X-Session-Id"); got != session {
		t.Errorf("X-Session-Id = %q, want %q", got, session)
	}
	if res.text() != final {
		t.Errorf("the final answer was not passed through verbatim:\n got %s\nwant %s", res.text(), final)
	}

	// tavilyd saw exactly one search call, with the session id in the body and
	// in the header, authenticated separately from the upstream.
	tavily := g.tavily.recorded()
	if len(tavily) != 1 {
		t.Fatalf("tavilyd calls = %d, want 1", len(tavily))
	}
	call := tavily[0]
	if call.path != "/search" {
		t.Errorf("tavilyd path = %q, want /search", call.path)
	}
	if got := call.body["query"]; got != "go context cancellation" {
		t.Errorf("tavilyd query = %v", got)
	}
	if got := call.body["max_results"]; got != float64(3) {
		t.Errorf("tavilyd max_results = %v, want 3", got)
	}
	if got := call.body["session_id"]; got != session {
		t.Errorf("tavilyd session_id = %v, want %q", got, session)
	}
	if got := call.header.Get("X-Session-Id"); got != session {
		t.Errorf("tavilyd X-Session-Id header = %q", got)
	}
	if got := call.header.Get("Authorization"); got != "Bearer "+testTavilyKey {
		t.Errorf("tavilyd Authorization = %q", got)
	}

	upstream := g.upstream.recorded()
	if len(upstream) != 2 {
		t.Fatalf("upstream calls = %d, want 2 (tool round + answer)", len(upstream))
	}
	if upstream[0].path != "/v1/chat/completions" {
		t.Errorf("upstream path = %q, want /v1/chat/completions", upstream[0].path)
	}
	if got := upstream[0].headers.Get("Authorization"); got != "Bearer "+testUpstreamKey {
		t.Errorf("upstream Authorization = %q", got)
	}
	if got := upstream[0].body["model"]; got != "Qwen4" {
		t.Errorf("upstream model = %v, want the configured Qwen4", got)
	}
	if names := toolNames(t, upstream[0].body["tools"]); strings.Join(names, ",") != "search,news,crawl" {
		t.Errorf("injected tools = %v, want search,news,crawl", names)
	}
	if _, ok := upstream[0].body["tool_choice"]; ok {
		t.Errorf("tool_choice was forwarded even though the client sent none")
	}
	if _, ok := upstream[0].body["stream"]; ok {
		t.Errorf("stream=false was forwarded, want it omitted")
	}
	if _, ok := upstream[0].body["session_id"]; ok {
		t.Errorf("session_id leaked into the upstream body")
	}

	// The follow-up request carries the assistant turn and the tool result.
	messages := messagesOf(t, upstream[1].body)
	if len(messages) != 3 {
		t.Fatalf("second upstream request has %d messages, want 3: %v", len(messages), messages)
	}
	assistant := messages[1]
	if assistant["role"] != "assistant" {
		t.Errorf("messages[1].role = %v, want assistant", assistant["role"])
	}
	calls, _ := assistant["tool_calls"].([]any)
	if len(calls) != 1 {
		t.Fatalf("assistant tool_calls = %v", assistant["tool_calls"])
	}
	first, _ := calls[0].(map[string]any)
	if first["id"] != "call_search_1" {
		t.Errorf("assistant tool call id = %v", first["id"])
	}
	toolMessage := messages[2]
	if toolMessage["role"] != "tool" {
		t.Errorf("messages[2].role = %v, want tool", toolMessage["role"])
	}
	if toolMessage["tool_call_id"] != "call_search_1" {
		t.Errorf("tool_call_id = %v, want call_search_1", toolMessage["tool_call_id"])
	}
	content, _ := toolMessage["content"].(string)
	var payload struct {
		Results []struct {
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
		Count int `json:"count"`
	}
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		t.Fatalf("tool result is not JSON: %v\n%s", err, content)
	}
	if len(payload.Results) != 1 || payload.Results[0].URL != "https://go.dev/doc/" {
		t.Errorf("tool result did not carry the search hit: %s", content)
	}
	if payload.Count != 1 {
		t.Errorf("tool result count = %d, want 1", payload.Count)
	}

	// Neither credential appears in the client's answer or in the log.
	for _, secret := range []string{testUpstreamKey, testTavilyKey} {
		if strings.Contains(res.text(), secret) {
			t.Errorf("the response body contains %q", secret)
		}
		if strings.Contains(g.logs.String(), secret) {
			t.Errorf("the log contains %q", secret)
		}
	}
	for _, recorded := range upstream {
		if strings.Contains(string(recorded.raw), testUpstreamKey) {
			t.Errorf("the upstream key was sent in a request body")
		}
	}
}

func TestClientToolsAndToolChoiceArePreserved(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	upstreamAnswer := toolCallBody(testToolCall("call_lookup_1", "lookup_order", `{"order_id":"A-1"}`))
	g.upstream.setScript(func(int, map[string]any) (int, string) {
		return http.StatusOK, upstreamAnswer
	})

	clientTool := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "lookup_order",
			"description": "Look up one order by id.",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"order_id": map[string]any{"type": "string"}},
				"required":   []any{"order_id"},
			},
		},
	}
	toolChoice := map[string]any{"type": "function", "function": map[string]any{"name": "lookup_order"}}
	res := g.chat(t, map[string]any{
		"messages":    []any{map[string]any{"role": "user", "content": "where is order A-1?"}},
		"tools":       []any{clientTool},
		"tool_choice": toolChoice,
	})

	if res.status != http.StatusOK {
		t.Fatalf("status = %d: %s", res.status, res.text())
	}
	if res.text() != upstreamAnswer {
		t.Errorf("a client-owned tool call must be passed through verbatim:\n got %s\nwant %s", res.text(), upstreamAnswer)
	}

	upstream := g.upstream.recorded()
	if len(upstream) != 1 {
		t.Fatalf("upstream calls = %d, want 1: a client tool must not trigger a gateway round", len(upstream))
	}
	names := toolNames(t, upstream[0].body["tools"])
	if strings.Join(names, ",") != "lookup_order,search,news,crawl" {
		t.Errorf("tools = %v, want the client tool first and the gateway tools appended", names)
	}
	choice, ok := upstream[0].body["tool_choice"].(map[string]any)
	if !ok {
		t.Fatalf("tool_choice was not forwarded: %v", upstream[0].body["tool_choice"])
	}
	function, _ := choice["function"].(map[string]any)
	if function["name"] != "lookup_order" {
		t.Errorf("tool_choice = %v, want the client's exact object", choice)
	}
	if calls := g.tavily.recorded(); len(calls) != 0 {
		t.Errorf("tavilyd was called %d times for a client-owned tool", len(calls))
	}
}

func TestClientToolNamedSearchIsNotHijacked(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	upstreamAnswer := toolCallBody(testToolCall("call_own_1", "search", `{"term":"internal"}`))
	g.upstream.setScript(func(int, map[string]any) (int, string) {
		return http.StatusOK, upstreamAnswer
	})

	res := g.chat(t, map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "search the local catalog"}},
		"tools": []any{map[string]any{
			"type":     "function",
			"function": map[string]any{"name": "search", "description": "search the internal catalog"},
		}},
	})
	if res.status != http.StatusOK {
		t.Fatalf("status = %d: %s", res.status, res.text())
	}
	upstream := g.upstream.recorded()
	names := toolNames(t, upstream[0].body["tools"])
	searchTools := 0
	for _, name := range names {
		if name == "search" {
			searchTools++
		}
	}
	if searchTools != 1 {
		t.Errorf("tools = %v: a client tool with a gateway name must win, not be duplicated", names)
	}
	tools, _ := upstream[0].body["tools"].([]any)
	first, _ := tools[0].(map[string]any)
	firstFunction, _ := first["function"].(map[string]any)
	if firstFunction["description"] != "search the internal catalog" {
		t.Errorf("tools[0] = %v, want the client's own definition", firstFunction)
	}
	if strings.Join(names, ",") != "search,news,crawl" {
		t.Errorf("tools = %v, want the client's search plus the two non-conflicting gateway tools", names)
	}
	if calls := g.tavily.recorded(); len(calls) != 0 {
		t.Errorf("the client's own search tool was executed against tavilyd")
	}
	if res.text() != upstreamAnswer {
		t.Errorf("the client tool call was not handed back unchanged")
	}
}

func TestToolChoiceIsForwardedOnlyOnTheFirstRound(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round == 0 {
			return http.StatusOK, toolCallBody(testToolCall("call_forced", "search", `{"query":"forced"}`))
		}
		return http.StatusOK, completionBody("answered after the forced call")
	})

	res := g.chat(t, map[string]any{
		"messages":    []any{map[string]any{"role": "user", "content": "search for me"}},
		"tool_choice": "required",
	})
	if res.status != http.StatusOK {
		t.Fatalf("status = %d: %s", res.status, res.text())
	}
	upstream := g.upstream.recorded()
	if len(upstream) != 2 {
		t.Fatalf("upstream calls = %d, want 2", len(upstream))
	}
	if got := upstream[0].body["tool_choice"]; got != "required" {
		t.Errorf("first round tool_choice = %v, want required", got)
	}
	if got, ok := upstream[1].body["tool_choice"]; ok {
		t.Errorf("second round re-sent tool_choice = %v; a forced call must not repeat", got)
	}
}

func TestMixedGatewayAndClientToolCalls(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round > 0 {
			t.Errorf("the loop must stop once the model asks for a client tool")
		}
		return http.StatusOK, toolCallBody(
			testToolCall("call_gw_1", "search", `{"query":"shipping status"}`),
			testToolCall("call_client_1", "lookup_order", `{"order_id":"A-9"}`),
		)
	})

	res := g.chat(t, map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "where is order A-9?"}},
		"tools": []any{map[string]any{
			"type":     "function",
			"function": map[string]any{"name": "lookup_order", "parameters": map[string]any{"type": "object"}},
		}},
	})
	if res.status != http.StatusOK {
		t.Fatalf("status = %d: %s", res.status, res.text())
	}
	if len(g.tavily.recorded()) != 1 {
		t.Errorf("the gateway call was not executed: %v", g.tavily.paths())
	}

	body := res.json(t)
	choices, _ := body["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("choices = %v", body["choices"])
	}
	choice, _ := choices[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Errorf("finish_reason = %v, want tool_calls", choice["finish_reason"])
	}
	message, _ := choice["message"].(map[string]any)
	calls, _ := message["tool_calls"].([]any)
	if len(calls) != 1 {
		t.Fatalf("the client received %d tool calls, want only its own", len(calls))
	}
	call, _ := calls[0].(map[string]any)
	if call["id"] != "call_client_1" {
		t.Errorf("client tool call id = %v, want call_client_1", call["id"])
	}
	if got := body["id"]; got != "chatcmpl-tools" {
		t.Errorf("the rest of the upstream answer was not preserved: id = %v", got)
	}
}

func TestMaxRoundsForcesFinalAnswer(t *testing.T) {
	t.Parallel()
	g := newGateway(t, func(c *Config) { c.MaxRounds = 2 })
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round < 2 {
			return http.StatusOK, toolCallBody(testToolCall(fmt.Sprintf("call_%d", round), "search", `{"query":"again"}`))
		}
		return http.StatusOK, completionBody("I stopped searching and answered.")
	})

	res := g.chat(t, map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "keep searching"}},
	})
	if res.status != http.StatusOK {
		t.Fatalf("status = %d: %s", res.status, res.text())
	}
	if !strings.Contains(res.text(), "I stopped searching") {
		t.Errorf("the client did not get the final answer: %s", res.text())
	}
	upstream := g.upstream.recorded()
	if len(upstream) != 3 {
		t.Fatalf("upstream calls = %d, want 3 (2 tool rounds + 1 forced answer)", len(upstream))
	}
	if got := upstream[2].body["tool_choice"]; got != "none" {
		t.Errorf("the final round sent tool_choice = %v, want \"none\"", got)
	}
	if tools, ok := upstream[2].body["tools"].([]any); !ok || len(tools) == 0 {
		t.Errorf("the final round dropped the tools instead of asking for an answer")
	}
	if calls := g.tavily.recorded(); len(calls) != 2 {
		t.Errorf("tavilyd calls = %d, want 2", len(calls))
	}
	// Both tool results must be in the final round's conversation.
	messages := messagesOf(t, upstream[2].body)
	toolMessages := 0
	for _, message := range messages {
		if message["role"] == "tool" {
			toolMessages++
		}
	}
	if toolMessages != 2 {
		t.Errorf("tool messages in the final round = %d, want 2", toolMessages)
	}
}

func TestUpstreamUnauthorizedIsCleanAndDoesNotLeakTheKey(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(int, map[string]any) (int, string) {
		// A server that echoes the credential it received. The proxy must not
		// repeat it to the client or into the log.
		return http.StatusUnauthorized, `{"error":{"message":"invalid api key: Bearer ` + testUpstreamKey + `","type":"authentication_error"}}`
	})

	res := g.chat(t, map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hello"}},
	})
	if res.status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", res.status, res.text())
	}
	if got := res.errorType(t); got != "upstream_error" {
		t.Errorf("error type = %q, want upstream_error", got)
	}
	if strings.Contains(res.text(), testUpstreamKey) {
		t.Errorf("the response leaked the upstream key: %s", res.text())
	}
	if strings.Contains(g.logs.String(), testUpstreamKey) {
		t.Errorf("the log leaked the upstream key")
	}
	if !strings.Contains(res.errorMessage(t), "credentials") {
		t.Errorf("message = %q, want an explanation about the gateway credentials", res.errorMessage(t))
	}
	if got := g.upstream.recorded()[0].headers.Get("Authorization"); got != "Bearer "+testUpstreamKey {
		t.Errorf("the upstream key was not sent to the upstream: %q", got)
	}
}

func TestUpstreamServerErrorIsClean(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(int, map[string]any) (int, string) {
		return http.StatusInternalServerError, `{"error":{"message":"CUDA out of memory ` + testUpstreamKey + `","type":"server_error"}}`
	})

	res := g.chat(t, map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hello"}},
	})
	if res.status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", res.status, res.text())
	}
	message := res.errorMessage(t)
	if !strings.Contains(message, "CUDA out of memory") {
		t.Errorf("message = %q, want the upstream reason", message)
	}
	if strings.Contains(message, testUpstreamKey) {
		t.Errorf("message leaked the upstream key: %q", message)
	}
	if !strings.Contains(message, "[redacted]") {
		t.Errorf("the echoed credential was not replaced: %q", message)
	}
}

func TestUpstreamRateLimitIsPassedThrough(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(int, map[string]any) (int, string) {
		return http.StatusTooManyRequests, `{"error":{"message":"slow down"}}`
	})
	res := g.chat(t, map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if res.status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", res.status)
	}
	if got := res.errorType(t); got != "rate_limit_error" {
		t.Errorf("error type = %q, want rate_limit_error", got)
	}
}

func TestGatewayAuth(t *testing.T) {
	t.Parallel()
	g := newGateway(t, func(c *Config) {
		c.AuthKeys = []string{testGatewayKey, testGatewayKey2}
	})
	body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}

	res := g.chat(t, body)
	if res.status != http.StatusUnauthorized {
		t.Fatalf("status without a key = %d, want 401: %s", res.status, res.text())
	}
	if got := res.errorType(t); got != "authentication_error" {
		t.Errorf("error type = %q", got)
	}
	if res.header.Get("WWW-Authenticate") == "" {
		t.Errorf("no WWW-Authenticate header on a 401")
	}

	wrong := g.do(t, http.MethodPost, "/v1/chat/completions", body, map[string]string{"Authorization": "Bearer nope"})
	if wrong.status != http.StatusUnauthorized {
		t.Errorf("status with a wrong key = %d, want 401", wrong.status)
	}

	ok := g.do(t, http.MethodPost, "/v1/chat/completions", body, map[string]string{"Authorization": "Bearer " + testGatewayKey})
	if ok.status != http.StatusOK {
		t.Errorf("status with a valid bearer key = %d, want 200: %s", ok.status, ok.text())
	}

	second := g.do(t, http.MethodPost, "/chat/completions", body, map[string]string{"X-Api-Key": testGatewayKey2})
	if second.status != http.StatusOK {
		t.Errorf("status with X-Api-Key = %d, want 200: %s", second.status, second.text())
	}

	models := g.do(t, http.MethodGet, "/v1/models", nil, nil)
	if models.status != http.StatusUnauthorized {
		t.Errorf("/v1/models without a key = %d, want 401", models.status)
	}
	models = g.do(t, http.MethodGet, "/v1/models", nil, map[string]string{"Authorization": "Bearer " + testGatewayKey})
	if models.status != http.StatusOK {
		t.Errorf("/v1/models with a key = %d, want 200", models.status)
	}

	health := g.do(t, http.MethodGet, "/healthz", nil, nil)
	if health.status != http.StatusOK {
		t.Errorf("/healthz = %d, want 200: probes cannot send a key", health.status)
	}
}

func TestSessionIDResolution(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round == 0 {
			return http.StatusOK, toolCallBody(testToolCall("call_s", "search", `{"query":"session"}`))
		}
		return http.StatusOK, completionBody("done")
	})

	t.Run("body wins over header", func(t *testing.T) {
		res := g.do(t, http.MethodPost, "/v1/chat/completions", map[string]any{
			"session_id": "body-session",
			"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
		}, map[string]string{"X-Session-Id": "header-session"})
		if got := res.header.Get("X-Session-Id"); got != "body-session" {
			t.Errorf("X-Session-Id = %q, want body-session", got)
		}
	})

	t.Run("header is used when the body has none", func(t *testing.T) {
		res := g.do(t, http.MethodPost, "/v1/chat/completions", map[string]any{
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}, map[string]string{"X-Session-Id": "header-session"})
		if got := res.header.Get("X-Session-Id"); got != "header-session" {
			t.Errorf("X-Session-Id = %q, want header-session", got)
		}
	})

	t.Run("a fresh UUID when neither is present", func(t *testing.T) {
		res := g.chat(t, map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}})
		got := res.header.Get("X-Session-Id")
		if !uuidV4Pattern.MatchString(got) {
			t.Errorf("X-Session-Id = %q, want a version 4 UUID", got)
		}
	})

	t.Run("an unsafe value is replaced", func(t *testing.T) {
		res := g.do(t, http.MethodPost, "/v1/chat/completions", map[string]any{
			"session_id": "bad session\r\nX-Injected: 1",
			"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
		}, nil)
		got := res.header.Get("X-Session-Id")
		if !uuidV4Pattern.MatchString(got) {
			t.Errorf("X-Session-Id = %q, want a replacement UUID", got)
		}
	})

	// Every tool call carries the session id, including the generated one.
	for _, call := range g.tavily.recorded() {
		if id, _ := call.body["session_id"].(string); id == "" {
			t.Errorf("%s was called without a session_id: %v", call.path, call.body)
		}
	}
}

var uuidV4Pattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestBodyLimit(t *testing.T) {
	t.Parallel()
	g := newGateway(t, func(c *Config) { c.MaxBodyBytes = 2048 })
	big := strings.Repeat("x", 8192)
	res := g.chat(t, map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": big}},
	})
	if res.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413: %s", res.status, res.text())
	}
	body := res.json(t)
	errObj, _ := body["error"].(map[string]any)
	if errObj["code"] != "request_too_large" {
		t.Errorf("code = %v, want request_too_large", errObj["code"])
	}
}

func TestModelsHealthAndRouting(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)

	models := g.do(t, http.MethodGet, "/v1/models", nil, nil)
	if models.status != http.StatusOK {
		t.Fatalf("/v1/models = %d", models.status)
	}
	body := models.json(t)
	data, _ := body["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("models = %v", body["data"])
	}
	model, _ := data[0].(map[string]any)
	if model["id"] != "Qwen4" {
		t.Errorf("model id = %v, want Qwen4", model["id"])
	}
	if alias := g.do(t, http.MethodGet, "/models", nil, nil); alias.status != http.StatusOK {
		t.Errorf("/models = %d, want 200", alias.status)
	}

	health := g.do(t, http.MethodGet, "/healthz", nil, nil)
	if health.status != http.StatusOK {
		t.Fatalf("/healthz = %d", health.status)
	}
	healthBody := health.json(t)
	if healthBody["status"] != "ok" {
		t.Errorf("health status = %v", healthBody["status"])
	}
	tools, _ := healthBody["tools"].([]any)
	if len(tools) != 3 {
		t.Errorf("health tools = %v, want the three gateway tools", tools)
	}
	for _, secret := range []string{testUpstreamKey, testTavilyKey} {
		if strings.Contains(health.text(), secret) {
			t.Errorf("/healthz leaked a credential")
		}
	}

	if got := g.do(t, http.MethodGet, "/v1/chat/completions", nil, nil); got.status != http.StatusMethodNotAllowed {
		t.Errorf("GET /v1/chat/completions = %d, want 405", got.status)
	}
	if got := g.do(t, http.MethodPost, "/v1/models", "{}", nil); got.status != http.StatusMethodNotAllowed {
		t.Errorf("POST /v1/models = %d, want 405", got.status)
	}
	if got := g.do(t, http.MethodGet, "/nope", nil, nil); got.status != http.StatusNotFound {
		t.Errorf("GET /nope = %d, want 404", got.status)
	}
}

func TestInvalidRequests(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)

	cases := []struct {
		name        string
		body        any
		contentType string
		wantStatus  int
		wantMessage string
	}{
		{
			name:        "not JSON",
			body:        "this is not json",
			wantStatus:  http.StatusBadRequest,
			wantMessage: "JSON object",
		},
		{
			name:        "no messages",
			body:        map[string]any{"model": "x"},
			wantStatus:  http.StatusBadRequest,
			wantMessage: "messages is required",
		},
		{
			name:        "empty messages",
			body:        map[string]any{"messages": []any{}},
			wantStatus:  http.StatusBadRequest,
			wantMessage: "must not be empty",
		},
		{
			name:        "message without a role",
			body:        map[string]any{"messages": []any{map[string]any{"content": "hi"}}},
			wantStatus:  http.StatusBadRequest,
			wantMessage: "role is required",
		},
		{
			name:        "tools is not an array",
			body:        map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}, "tools": "nope"},
			wantStatus:  http.StatusBadRequest,
			wantMessage: "tools must be an array",
		},
		{
			name:        "stream is not a bool",
			body:        map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}, "stream": "yes"},
			wantStatus:  http.StatusBadRequest,
			wantMessage: "stream must be a boolean",
		},
		{
			name:        "wrong content type",
			body:        map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}},
			contentType: "text/plain",
			wantStatus:  http.StatusUnsupportedMediaType,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{}
			if tc.contentType != "" {
				headers["Content-Type"] = tc.contentType
			}
			if tc.body == nil {
				t.Fatal("test case has no body")
			}
			res := g.do(t, http.MethodPost, "/v1/chat/completions", tc.body, headers)
			if res.status != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", res.status, tc.wantStatus, res.text())
			}
			if tc.wantMessage != "" && !strings.Contains(res.errorMessage(t), tc.wantMessage) {
				t.Errorf("message = %q, want it to contain %q", res.errorMessage(t), tc.wantMessage)
			}
			if got := res.errorType(t); got == "" {
				t.Errorf("the error object has no type: %s", res.text())
			}
		})
	}
	if calls := g.upstream.recorded(); len(calls) != 0 {
		t.Errorf("an invalid request reached the upstream %d times", len(calls))
	}
}

func TestToolFailureIsReportedToTheModel(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.tavily.on("/search", func(w http.ResponseWriter, body map[string]any) {
		writeTestJSON(w, http.StatusInternalServerError, map[string]any{"detail": map[string]any{"error": "searxng exploded"}})
	})
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round == 0 {
			return http.StatusOK, toolCallBody(testToolCall("call_s", "search", `{"query":"anything"}`))
		}
		return http.StatusOK, completionBody("the search failed, so I answered without it")
	})

	res := g.chat(t, map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if res.status != http.StatusOK {
		t.Fatalf("status = %d, want 200: a failed tool must not fail the request: %s", res.status, res.text())
	}
	upstream := g.upstream.recorded()
	messages := messagesOf(t, upstream[1].body)
	toolMessage := messages[len(messages)-1]
	content, _ := toolMessage["content"].(string)
	if !strings.Contains(content, "searxng exploded") {
		t.Errorf("the model did not see the tool failure: %s", content)
	}
	if !strings.Contains(content, "error") {
		t.Errorf("the tool result is not an error object: %s", content)
	}
	if strings.Contains(g.logs.String(), testTavilyKey) {
		t.Errorf("the tool log leaked the tavilyd key")
	}
}

func TestToolArgumentsErrorReachesTheModel(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round == 0 {
			return http.StatusOK, toolCallBody(testToolCall("call_bad", "search", `{"max_results":3}`))
		}
		return http.StatusOK, completionBody("I will retry with a query")
	})
	res := g.chat(t, map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if res.status != http.StatusOK {
		t.Fatalf("status = %d: %s", res.status, res.text())
	}
	if calls := g.tavily.recorded(); len(calls) != 0 {
		t.Errorf("a call without a query still hit tavilyd")
	}
	messages := messagesOf(t, g.upstream.recorded()[1].body)
	content, _ := messages[len(messages)-1]["content"].(string)
	if !strings.Contains(content, "query is required") {
		t.Errorf("tool result = %s, want the argument error", content)
	}
}

// helpers ------------------------------------------------------------------

func toolNames(t *testing.T, value any) []string {
	t.Helper()
	tools, ok := value.([]any)
	if !ok {
		t.Fatalf("tools is not an array: %v", value)
	}
	names := make([]string, 0, len(tools))
	for _, entry := range tools {
		tool, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("tool is not an object: %v", entry)
		}
		function, _ := tool["function"].(map[string]any)
		name, _ := function["name"].(string)
		names = append(names, name)
	}
	return names
}

func messagesOf(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["messages"].([]any)
	if !ok {
		t.Fatalf("messages is not an array: %v", body["messages"])
	}
	out := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		message, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("message is not an object: %v", entry)
		}
		out = append(out, message)
	}
	return out
}
