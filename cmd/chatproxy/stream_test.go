package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// streamToolRound scripts one assistant turn that talks, then asks for a tool.
func streamToolRound(id, name, arguments string, parts ...string) string {
	out := sseEventChunk(map[string]any{"role": "assistant", "content": ""}, nil)
	for _, part := range parts {
		out += sseEventChunk(map[string]any{"content": part}, nil)
	}
	return out +
		sseToolCall(0, id, name, "") +
		sseToolCall(0, "", "", arguments) +
		sseEventChunk(map[string]any{}, "tool_calls") +
		sseDone
}

// streamAnswer scripts a final turn: role, text, finish_reason stop (the [DONE]
// marker and any usage chunk are appended by the caller).
func streamAnswer(parts ...string) string {
	out := sseEventChunk(map[string]any{"role": "assistant", "content": ""}, nil)
	for _, part := range parts {
		out += sseEventChunk(map[string]any{"content": part}, nil)
	}
	return out + sseEventChunk(map[string]any{}, "stop")
}

func TestStreamingSearchToolLoopIsIncremental(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)

	gate := make(chan struct{})
	released := false
	release := func() {
		if !released {
			released = true
			close(gate)
		}
	}
	t.Cleanup(release)

	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round == 0 {
			return http.StatusOK, streamToolRound("call_stream_1", "search", `{"query":"go cancellation"}`, "Let me ", "search.")
		}
		// The second round must not answer until the test says so, which proves
		// the text of the first round reached the client first.
		<-gate
		return http.StatusOK, streamAnswer("Cancellation ", "propagates.") + sseUsage(20, 7, 27) + sseDone
	})

	session := "session-stream-1"
	resp, events := g.openStream(t, map[string]any{
		"model":      "Qwen4",
		"stream":     true,
		"session_id": session,
		"messages":   []any{map[string]any{"role": "user", "content": "how does cancellation work?"}},
	}, nil)

	if resp.status != http.StatusOK {
		t.Fatalf("status = %d", resp.status)
	}
	if ct := resp.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if got := resp.header.Get("X-Session-Id"); got != session {
		t.Errorf("X-Session-Id = %q, want %q", got, session)
	}

	role := nextEvent(t, events)
	roleChunk := chunkObject(t, role.payload)
	choices, _ := roleChunk["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("role chunk choices = %v", roleChunk["choices"])
	}
	first, _ := choices[0].(map[string]any)
	delta, _ := first["delta"].(map[string]any)
	if delta["role"] != "assistant" {
		t.Errorf("first delta role = %v, want assistant", delta["role"])
	}
	completionID, _ := roleChunk["id"].(string)

	// The first round's text arrives while round two is still blocked.
	if text, ok := chunkText(t, nextEvent(t, events).payload); !ok || text != "Let me " {
		t.Errorf("first text delta = %q, want %q", text, "Let me ")
	}
	if text, ok := chunkText(t, nextEvent(t, events).payload); !ok || text != "search." {
		t.Errorf("second text delta = %q, want %q", text, "search.")
	}

	release()
	rest := drainEvents(t, events)

	var (
		answer        strings.Builder
		sawToolCall   bool
		sawToolFinish bool
		finishReason  string
		usageTotal    float64
		sawDone       bool
	)
	for _, payload := range rest {
		if payload == "[DONE]" {
			sawDone = true
			continue
		}
		chunk := chunkObject(t, payload)
		if id, _ := chunk["id"].(string); id != completionID {
			t.Errorf("chunk id = %q, want one stable %q", id, completionID)
		}
		chunkChoices, _ := chunk["choices"].([]any)
		if len(chunkChoices) == 0 {
			if usage, ok := chunk["usage"].(map[string]any); ok {
				usageTotal, _ = usage["total_tokens"].(float64)
			}
			continue
		}
		choice, _ := chunkChoices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if calls, ok := delta["tool_calls"].([]any); ok && len(calls) > 0 {
			sawToolCall = true
		}
		if text, ok := delta["content"].(string); ok {
			answer.WriteString(text)
		}
		if reason, ok := choice["finish_reason"].(string); ok {
			if reason == "tool_calls" {
				sawToolFinish = true
			}
			finishReason = reason
		}
	}

	if !sawDone {
		t.Errorf("the stream did not end with [DONE]")
	}
	if sawToolCall {
		t.Errorf("the gateway's own search tool call was forwarded to the client")
	}
	if sawToolFinish {
		t.Errorf("the intermediate finish_reason tool_calls reached the client")
	}
	if finishReason != "stop" {
		t.Errorf("finish_reason = %q, want stop", finishReason)
	}
	if got := answer.String(); got != "Cancellation propagates." {
		t.Errorf("answer text = %q, want %q", got, "Cancellation propagates.")
	}
	if usageTotal != 27 {
		t.Errorf("usage total_tokens = %v, want 27", usageTotal)
	}

	// The tool actually ran, with the session id, and its result came back to
	// the model in the second round.
	tavily := g.tavily.recorded()
	if len(tavily) != 1 {
		t.Fatalf("tavilyd calls = %d, want 1", len(tavily))
	}
	if got := tavily[0].body["query"]; got != "go cancellation" {
		t.Errorf("search query = %v", got)
	}
	if got := tavily[0].body["session_id"]; got != session {
		t.Errorf("search session_id = %v, want %q", got, session)
	}

	upstream := g.upstream.recorded()
	if len(upstream) != 2 {
		t.Fatalf("upstream calls = %d, want 2", len(upstream))
	}
	if got := upstream[0].body["stream"]; got != true {
		t.Errorf("stream was not forwarded upstream: %v", got)
	}
	messages := messagesOf(t, upstream[1].body)
	if len(messages) != 3 {
		t.Fatalf("second round messages = %d, want 3: %v", len(messages), messages)
	}
	if messages[2]["role"] != "tool" {
		t.Errorf("messages[2].role = %v, want tool", messages[2]["role"])
	}
	if messages[2]["tool_call_id"] != "call_stream_1" {
		t.Errorf("tool_call_id = %v, want call_stream_1", messages[2]["tool_call_id"])
	}
	content, _ := messages[2]["content"].(string)
	if !strings.Contains(content, "https://go.dev/doc/") {
		t.Errorf("the tool result did not carry the search hit: %s", content)
	}
}

func TestStreamingNewsAndCrawl(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round == 0 {
			return http.StatusOK,
				sseEventChunk(map[string]any{"role": "assistant", "content": ""}, nil) +
					sseToolCall(0, "call_news", "news", `{"query":"qwen4 release","max_results":2}`) +
					sseToolCall(1, "call_crawl", "crawl", `{"url":"https://example.com/post"}`) +
					sseEventChunk(map[string]any{}, "tool_calls") +
					sseDone
		}
		return http.StatusOK, streamAnswer("done") + sseDone
	})

	resp, events := g.openStream(t, map[string]any{
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "what is new?"}},
	}, nil)
	if resp.status != http.StatusOK {
		t.Fatalf("status = %d", resp.status)
	}
	rest := drainEvents(t, events)
	if rest[len(rest)-1] != "[DONE]" {
		t.Fatalf("the stream did not end with [DONE]: %v", rest)
	}

	// The two tools run in parallel, so only the set of calls is deterministic.
	var (
		sawNews     bool
		sawFallback bool
		sawCrawl    bool
	)
	for _, request := range g.tavily.recorded() {
		switch request.path {
		case "/news":
			sawNews = true
		case "/search":
			if request.body["topic"] == "news" {
				sawFallback = true
			}
		case "/crawl":
			sawCrawl = true
			if got := request.body["url"]; got != "https://example.com/post" {
				t.Errorf("crawl url = %v", got)
			}
		}
	}
	if !sawNews || !sawFallback || !sawCrawl {
		t.Errorf("tavilyd calls = %v, want /news, its /search fallback and /crawl", g.tavily.paths())
	}

	upstream := g.upstream.recorded()
	messages := messagesOf(t, upstream[1].body)
	if len(messages) != 4 {
		t.Fatalf("messages = %d, want user + assistant + two tool results: %v", len(messages), messages)
	}
	if messages[2]["tool_call_id"] != "call_news" || messages[3]["tool_call_id"] != "call_crawl" {
		t.Errorf("tool results are in the wrong order: %v, %v", messages[2]["tool_call_id"], messages[3]["tool_call_id"])
	}
	newsContent, _ := messages[2]["content"].(string)
	if !strings.Contains(newsContent, "topic=news") {
		t.Errorf("the news result does not explain the fallback: %s", newsContent)
	}
	crawlContent, _ := messages[3]["content"].(string)
	if !strings.Contains(crawlContent, "Context cancellation propagates") {
		t.Errorf("the crawl result does not carry the page text: %s", crawlContent)
	}
}

func TestStreamingClientToolCallIsForwarded(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round > 0 {
			t.Errorf("a client tool call must end the loop")
		}
		return http.StatusOK,
			sseEventChunk(map[string]any{"role": "assistant", "content": ""}, nil) +
				sseEventChunk(map[string]any{"content": "Checking your order."}, nil) +
				sseToolCall(0, "call_lookup", "lookup_order", "") +
				sseToolCall(0, "", "", `{"order_id":"A-1"}`) +
				sseEventChunk(map[string]any{}, "tool_calls") +
				sseDone
	})

	_, events := g.openStream(t, map[string]any{
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "where is A-1?"}},
		"tools": []any{map[string]any{
			"type":     "function",
			"function": map[string]any{"name": "lookup_order", "parameters": map[string]any{"type": "object"}},
		}},
	}, nil)

	var (
		answer       strings.Builder
		callID       string
		callName     string
		arguments    string
		finishReason string
	)
	for _, payload := range drainEvents(t, events) {
		if payload == "[DONE]" {
			continue
		}
		chunk := chunkObject(t, payload)
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if text, ok := delta["content"].(string); ok {
			answer.WriteString(text)
		}
		if calls, ok := delta["tool_calls"].([]any); ok {
			for _, entry := range calls {
				call, _ := entry.(map[string]any)
				if id, ok := call["id"].(string); ok {
					callID = id
				}
				function, _ := call["function"].(map[string]any)
				if name, ok := function["name"].(string); ok {
					callName = name
				}
				if args, ok := function["arguments"].(string); ok {
					arguments += args
				}
			}
		}
		if reason, ok := choice["finish_reason"].(string); ok {
			finishReason = reason
		}
	}

	if answer.String() != "Checking your order." {
		t.Errorf("text = %q", answer.String())
	}
	if callID != "call_lookup" {
		t.Errorf("tool call id = %q, want call_lookup", callID)
	}
	if callName != "lookup_order" {
		t.Errorf("tool name = %q", callName)
	}
	if arguments != `{"order_id":"A-1"}` {
		t.Errorf("arguments = %q", arguments)
	}
	if finishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", finishReason)
	}
	if calls := g.tavily.recorded(); len(calls) != 0 {
		t.Errorf("tavilyd was called for a client-owned tool")
	}
}

func TestStreamingUpstreamErrorBeforeStartIsJSON(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(int, map[string]any) (int, string) {
		return http.StatusUnauthorized, `{"error":{"message":"bad key ` + testUpstreamKey + `"}}`
	})
	res := g.do(t, http.MethodPost, "/v1/chat/completions", map[string]any{
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if res.status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", res.status, res.text())
	}
	var body map[string]any
	if err := json.Unmarshal(res.body, &body); err != nil {
		t.Fatalf("a failure before the stream started must be JSON: %v\n%s", err, res.body)
	}
	if !strings.Contains(res.text(), "credentials") {
		t.Errorf("body = %s", res.body)
	}
	if strings.Contains(res.text(), testUpstreamKey) {
		t.Errorf("the key leaked into the error body")
	}
}

func TestStreamingUpstreamErrorMidStream(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(int, map[string]any) (int, string) {
		return http.StatusOK,
			sseEventChunk(map[string]any{"role": "assistant", "content": ""}, nil) +
				sseEventChunk(map[string]any{"content": "partial "}, nil) +
				"data: " + `{"error":{"message":"model crashed with ` + testUpstreamKey + `"}}` + "\n\n" +
				sseDone
	})
	resp, events := g.openStream(t, map[string]any{
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if resp.status != http.StatusOK {
		t.Fatalf("status = %d, want 200: the stream had already started", resp.status)
	}

	collected := drainEvents(t, events)
	var (
		sawError bool
		sawDone  bool
	)
	for _, payload := range collected {
		if payload == "[DONE]" {
			sawDone = true
			continue
		}
		chunk := chunkObject(t, payload)
		if errObj, ok := chunk["error"].(map[string]any); ok {
			sawError = true
			message, _ := errObj["message"].(string)
			if !strings.Contains(message, "model crashed") {
				t.Errorf("error message = %q", message)
			}
			if strings.Contains(message, testUpstreamKey) {
				t.Errorf("the error event leaked the upstream key")
			}
		}
	}
	if !sawError {
		t.Errorf("no error event in %v", collected)
	}
	if !sawDone {
		t.Errorf("the stream did not end with [DONE] after the error")
	}
}

func TestStreamingUsageIsSummedAcrossRounds(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round == 0 {
			return http.StatusOK,
				sseEventChunk(map[string]any{"role": "assistant", "content": ""}, nil) +
					sseToolCall(0, "call_s", "search", `{"query":"usage"}`) +
					sseEventChunk(map[string]any{}, "tool_calls") +
					sseUsage(10, 2, 12) +
					sseDone
		}
		return http.StatusOK, streamAnswer("answer") + sseUsage(20, 5, 25) + sseDone
	})

	_, events := g.openStream(t, map[string]any{
		"stream":         true,
		"messages":       []any{map[string]any{"role": "user", "content": "hi"}},
		"stream_options": map[string]any{"include_usage": true},
	}, nil)

	var usage map[string]any
	for _, payload := range drainEvents(t, events) {
		if payload == "[DONE]" {
			continue
		}
		chunk := chunkObject(t, payload)
		if choices, _ := chunk["choices"].([]any); len(choices) > 0 {
			continue
		}
		if raw, ok := chunk["usage"].(map[string]any); ok {
			usage = raw
		}
	}
	if usage == nil {
		t.Fatal("no usage chunk was emitted")
	}
	if usage["total_tokens"] != float64(37) {
		t.Errorf("total_tokens = %v, want 37 (12 + 25)", usage["total_tokens"])
	}
	if usage["prompt_tokens"] != float64(30) {
		t.Errorf("prompt_tokens = %v, want 30", usage["prompt_tokens"])
	}
	if g.upstream.recorded()[0].body["stream_options"] == nil {
		t.Errorf("stream_options was not forwarded upstream")
	}
}

func TestStreamingMaxRounds(t *testing.T) {
	t.Parallel()
	g := newGateway(t, func(c *Config) { c.MaxRounds = 1 })
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round == 0 {
			return http.StatusOK, streamToolRound("call_1", "search", `{"query":"once"}`)
		}
		if got := body["tool_choice"]; got != "none" {
			t.Errorf("final round tool_choice = %v, want none", got)
		}
		return http.StatusOK, streamAnswer("final answer") + sseDone
	})

	_, events := g.openStream(t, map[string]any{
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "search forever"}},
	}, nil)
	collected := drainEvents(t, events)

	var answer strings.Builder
	for _, payload := range collected {
		if payload == "[DONE]" {
			continue
		}
		text, _ := chunkText(t, payload)
		answer.WriteString(text)
	}
	if answer.String() != "final answer" {
		t.Errorf("answer = %q, want the forced final answer", answer.String())
	}
	if calls := g.upstream.callCount(); calls != 2 {
		t.Errorf("upstream calls = %d, want 2 (one tool round, one forced answer)", calls)
	}
	if calls := g.tavily.recorded(); len(calls) != 1 {
		t.Errorf("tavilyd calls = %d, want 1", len(calls))
	}
}

func TestStreamingReasoningContentIsForwarded(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(int, map[string]any) (int, string) {
		return http.StatusOK,
			sseEventChunk(map[string]any{"role": "assistant", "content": ""}, nil) +
				sseEventChunk(map[string]any{"reasoning_content": "thinking about it"}, nil) +
				sseEventChunk(map[string]any{"content": "answer"}, nil) +
				sseEventChunk(map[string]any{}, "stop") +
				sseDone
	})

	_, events := g.openStream(t, map[string]any{
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)

	var reasoning string
	for _, payload := range drainEvents(t, events) {
		if payload == "[DONE]" {
			continue
		}
		chunk := chunkObject(t, payload)
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if text, ok := delta["reasoning_content"].(string); ok {
			reasoning += text
		}
	}
	if reasoning != "thinking about it" {
		t.Errorf("reasoning_content = %q, want it forwarded", reasoning)
	}
}

func TestStreamingSecondChoiceIsForwardedNotIntercepted(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	second := map[string]any{
		"id":      "chatcmpl-stream",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "Qwen4",
		"choices": []any{map[string]any{
			"index":         1,
			"delta":         map[string]any{"content": "second choice text"},
			"finish_reason": nil,
		}},
	}
	payload, err := json.Marshal(second)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	g.upstream.setScript(func(round int, body map[string]any) (int, string) {
		if round > 0 {
			t.Errorf("a second-choice turn must not continue the loop")
		}
		return http.StatusOK, "data: " + string(payload) + "\n\n" + sseDone
	})

	_, events := g.openStream(t, map[string]any{
		"stream":   true,
		"n":        2,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	var text string
	for _, item := range drainEvents(t, events) {
		if item == "[DONE]" {
			continue
		}
		chunk := chunkObject(t, item)
		choices, _ := chunk["choices"].([]any)
		for _, entry := range choices {
			choice, _ := entry.(map[string]any)
			if choice["index"] != float64(1) {
				continue
			}
			delta, _ := choice["delta"].(map[string]any)
			if value, ok := delta["content"].(string); ok {
				text += value
			}
		}
	}
	if text != "second choice text" {
		t.Errorf("second choice text = %q, want it forwarded", text)
	}
	if calls := g.tavily.recorded(); len(calls) != 0 {
		t.Errorf("tavilyd was called for a non-intercepted choice")
	}
}

func TestStreamingSessionHeaderOnError(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(int, map[string]any) (int, string) {
		return http.StatusBadGateway, `{"error":{"message":"boom"}}`
	})
	res := g.do(t, http.MethodPost, "/v1/chat/completions", map[string]any{
		"stream":     true,
		"session_id": "err-session",
		"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if res.status != http.StatusBadGateway {
		t.Fatalf("status = %d", res.status)
	}
	if got := res.header.Get("X-Session-Id"); got != "err-session" {
		t.Errorf("X-Session-Id on a failure = %q, want err-session", got)
	}
}

func TestStreamingLongLineIsRejected(t *testing.T) {
	t.Parallel()
	g := newGateway(t, nil)
	g.upstream.setScript(func(int, map[string]any) (int, string) {
		return http.StatusOK, "data: " + strings.Repeat("x", maxSSELineBytes+(1<<10)) + "\n\n"
	})
	res := g.do(t, http.MethodPost, "/v1/chat/completions", map[string]any{
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	// Nothing valid was parsed before the failure, so the client gets a plain
	// JSON error with a status rather than an empty 200 stream.
	if res.status != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", res.status, res.text())
	}
	if got := res.errorType(t); got != "upstream_error" {
		t.Errorf("error type = %q", got)
	}
}
