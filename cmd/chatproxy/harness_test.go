package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testUpstreamKey = "upstream-secret-key-must-not-leak"
	testTavilyKey   = "tavilyd-secret-key-must-not-leak"
	testGatewayKey  = "gateway-key-1"
	testGatewayKey2 = "gateway-key-2"
)

// ---------------------------------------------------------------------------
// scripted upstream model server
// ---------------------------------------------------------------------------

// upstreamScript answers one upstream call. round is zero-based, so a test can
// script "first the model calls a tool, then it answers".
type upstreamScript func(round int, body map[string]any) (status int, payload string)

type recordedUpstream struct {
	path    string
	headers http.Header
	body    map[string]any
	raw     []byte
}

type fakeUpstream struct {
	t      *testing.T
	mu     sync.Mutex
	calls  []recordedUpstream
	script upstreamScript
	server *httptest.Server
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{t: t}
	f.script = func(int, map[string]any) (int, string) {
		return http.StatusOK, completionBody("the default answer")
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("fake upstream: read body: %v", err)
			return
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("fake upstream: decode body: %v", err)
		}

		f.mu.Lock()
		round := len(f.calls)
		f.calls = append(f.calls, recordedUpstream{
			path:    r.URL.Path,
			headers: r.Header.Clone(),
			body:    body,
			raw:     raw,
		})
		script := f.script
		f.mu.Unlock()

		status, payload := script(round, body)
		contentType := "application/json"
		if strings.HasPrefix(payload, "data:") {
			contentType = "text/event-stream"
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		flusher, _ := w.(http.Flusher)
		if flusher != nil && contentType == "text/event-stream" {
			for _, event := range splitEvents(payload) {
				if _, err := io.WriteString(w, event); err != nil {
					return
				}
				flusher.Flush()
			}
			return
		}
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func splitEvents(stream string) []string {
	var events []string
	for len(stream) > 0 {
		index := strings.Index(stream, "\n\n")
		if index < 0 {
			events = append(events, stream)
			break
		}
		events = append(events, stream[:index+2])
		stream = stream[index+2:]
	}
	return events
}

func (f *fakeUpstream) setScript(script upstreamScript) {
	f.mu.Lock()
	f.script = script
	f.mu.Unlock()
}

func (f *fakeUpstream) recorded() []recordedUpstream {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedUpstream, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeUpstream) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// ---------------------------------------------------------------------------
// fake tavilyd API
// ---------------------------------------------------------------------------

type tavilyHandler func(w http.ResponseWriter, body map[string]any)

type recordedTavily struct {
	path   string
	body   map[string]any
	header http.Header
}

type fakeTavily struct {
	t        *testing.T
	mu       sync.Mutex
	requests []recordedTavily
	handlers map[string]tavilyHandler
	server   *httptest.Server
}

func newFakeTavily(t *testing.T) *fakeTavily {
	t.Helper()
	f := &fakeTavily{t: t, handlers: map[string]tavilyHandler{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("fake tavilyd: read body: %v", err)
			return
		}
		var body map[string]any
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("fake tavilyd: decode body: %v", err)
			}
		}
		f.mu.Lock()
		f.requests = append(f.requests, recordedTavily{path: r.URL.Path, body: body, header: r.Header.Clone()})
		handler := f.handlers[r.URL.Path]
		f.mu.Unlock()

		if handler != nil {
			handler(w, body)
			return
		}
		switch r.URL.Path {
		case "/search":
			writeTestJSON(w, http.StatusOK, map[string]any{
				"query": body["query"],
				"results": []any{
					map[string]any{
						"title":   "Go documentation",
						"url":     "https://go.dev/doc/",
						"content": "The Go programming language documentation covers context cancellation.",
						"score":   0.91,
					},
				},
				"request_id": "req-search",
			})
		case "/news":
			// The route does not exist in tavilyd yet; the proxy must fall back.
			writeTestJSON(w, http.StatusNotFound, map[string]any{"detail": map[string]any{"error": "Not found"}})
		case "/crawl":
			writeTestJSON(w, http.StatusOK, map[string]any{
				"base_url": body["url"],
				"results": []any{map[string]any{
					"url":         body["url"],
					"raw_content": "# Crawled page\n\nContext cancellation propagates through the tree.",
				}},
				"request_id": "req-crawl",
			})
		default:
			writeTestJSON(w, http.StatusNotFound, map[string]any{"detail": map[string]any{"error": "Not found"}})
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeTavily) on(path string, handler tavilyHandler) {
	f.mu.Lock()
	f.handlers[path] = handler
	f.mu.Unlock()
}

func (f *fakeTavily) recorded() []recordedTavily {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedTavily, len(f.requests))
	copy(out, f.requests)
	return out
}

func (f *fakeTavily) paths() []string {
	requests := f.recorded()
	out := make([]string, 0, len(requests))
	for _, request := range requests {
		out = append(out, request.path)
	}
	return out
}

// ---------------------------------------------------------------------------
// gateway under test
// ---------------------------------------------------------------------------

type gateway struct {
	t        *testing.T
	cfg      Config
	upstream *fakeUpstream
	tavily   *fakeTavily
	server   *httptest.Server
	proxy    *proxy
	logs     *safeBuffer
}

// safeBuffer collects the proxy's log output so a test can prove a credential
// never reaches it. The log handler is written from several goroutines.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newGateway(t *testing.T, mutate func(*Config)) *gateway {
	t.Helper()
	upstream := newFakeUpstream(t)
	tavily := newFakeTavily(t)
	cfg := Config{
		Addr:               ":0",
		UpstreamBaseURL:    upstream.server.URL + "/v1",
		UpstreamAPIKey:     testUpstreamKey,
		UpstreamModel:      "Qwen4",
		TavilyURL:          tavily.server.URL,
		TavilyAPIKey:       testTavilyKey,
		MaxRounds:          4,
		Timeout:            15 * time.Second,
		ToolTimeout:        5 * time.Second,
		MaxBodyBytes:       1 << 20,
		MaxUpstreamBytes:   1 << 20,
		MaxToolResultBytes: 8 << 10,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	logs := &safeBuffer{}
	handlerLog := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	handler := newProxy(cfg, handlerLog)
	server := httptest.NewServer(handler.handler())
	t.Cleanup(server.Close)
	return &gateway{t: t, cfg: cfg, upstream: upstream, tavily: tavily, server: server, proxy: handler, logs: logs}
}

type apiResult struct {
	status int
	header http.Header
	body   []byte
}

func (r apiResult) json(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(r.body, &out); err != nil {
		t.Fatalf("response is not a JSON object: %v\nbody: %s", err, r.body)
	}
	return out
}

func (r apiResult) text() string { return string(r.body) }

func (r apiResult) errorMessage(t *testing.T) string {
	t.Helper()
	obj := r.json(t)
	detail, ok := obj["error"].(map[string]any)
	if !ok {
		t.Fatalf("response has no error object: %s", r.body)
	}
	message, _ := detail["message"].(string)
	return message
}

func (r apiResult) errorType(t *testing.T) string {
	t.Helper()
	detail, _ := r.json(t)["error"].(map[string]any)
	typ, _ := detail["type"].(string)
	return typ
}

func (g *gateway) do(t *testing.T, method, path string, body any, headers map[string]string) apiResult {
	t.Helper()
	var reader io.Reader
	switch value := body.(type) {
	case nil:
	case string:
		reader = strings.NewReader(value)
	case []byte:
		reader = bytes.NewReader(value)
	default:
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("encode request: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, g.server.URL+path, reader)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := g.server.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return apiResult{status: resp.StatusCode, header: resp.Header.Clone(), body: raw}
}

func (g *gateway) chat(t *testing.T, body any) apiResult {
	t.Helper()
	return g.do(t, http.MethodPost, "/v1/chat/completions", body, nil)
}

// streamResponse is the part of an open streaming response a test asserts on.
// The body itself is owned by the SSE reader and closed by t.Cleanup, which is
// why it is not handed back (bodyclose cannot see through the cleanup).
type streamResponse struct {
	status int
	header http.Header
}

// openStream posts a streaming request and returns the response status/headers
// plus a channel of SSE payloads.
func (g *gateway) openStream(t *testing.T, body any, headers map[string]string) (streamResponse, <-chan sseEvent) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode request: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.server.URL+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := g.server.Client().Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return streamResponse{status: resp.StatusCode, header: resp.Header.Clone()}, readSSE(t, resp.Body)
}

// ---------------------------------------------------------------------------
// SSE client reader
// ---------------------------------------------------------------------------

type sseEvent struct {
	payload string
	err     error
}

func readSSE(t *testing.T, body io.Reader) <-chan sseEvent {
	t.Helper()
	events := make(chan sseEvent, 128)
	go func() {
		defer close(events)
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 32<<10), 1<<20)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			payload, ok := strings.CutPrefix(line, "data:")
			if !ok {
				continue
			}
			events <- sseEvent{payload: strings.TrimSpace(payload)}
		}
		if err := scanner.Err(); err != nil {
			events <- sseEvent{err: err}
		}
	}()
	return events
}

func nextEvent(t *testing.T, events <-chan sseEvent) sseEvent {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok {
			t.Fatalf("the event stream ended early")
		}
		if event.err != nil {
			t.Fatalf("reading the event stream: %v", event.err)
		}
		return event
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for an event")
	}
	return sseEvent{}
}

// drainEvents reads until [DONE] and returns every payload it saw.
func drainEvents(t *testing.T, events <-chan sseEvent) []string {
	t.Helper()
	var out []string
	for {
		event := nextEvent(t, events)
		out = append(out, event.payload)
		if event.payload == "[DONE]" {
			return out
		}
	}
}

func chunkObject(t *testing.T, payload string) map[string]any {
	t.Helper()
	if payload == "[DONE]" {
		t.Fatalf("expected a chunk, got [DONE]")
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(payload), &out); err != nil {
		t.Fatalf("chunk is not JSON: %v\n%s", err, payload)
	}
	return out
}

func chunkText(t *testing.T, payload string) (string, bool) {
	t.Helper()
	chunk := chunkObject(t, payload)
	choices, _ := chunk["choices"].([]any)
	if len(choices) == 0 {
		return "", false
	}
	choice, _ := choices[0].(map[string]any)
	delta, _ := choice["delta"].(map[string]any)
	content, ok := delta["content"].(string)
	return content, ok
}

// ---------------------------------------------------------------------------
// payload builders
// ---------------------------------------------------------------------------

func completionBody(content string) string {
	raw, err := json.Marshal(map[string]any{
		"id":      "chatcmpl-final",
		"object":  "chat.completion",
		"created": 1,
		"model":   "Qwen4",
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": content},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// toolCallBody scripts a non-streaming answer that asks for tool calls.
func toolCallBody(calls ...map[string]any) string {
	raw, err := json.Marshal(map[string]any{
		"id":      "chatcmpl-tools",
		"object":  "chat.completion",
		"created": 1,
		"model":   "Qwen4",
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": nil, "tool_calls": calls},
			"finish_reason": "tool_calls",
		}},
	})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func testToolCall(id, name, arguments string) map[string]any {
	return map[string]any{
		"id":   id,
		"type": "function",
		"function": map[string]any{
			"name":      name,
			"arguments": arguments,
		},
	}
}

// sseChunk renders one chat.completion.chunk event.
func sseEventChunk(delta map[string]any, finish any) string {
	raw, err := json.Marshal(map[string]any{
		"id":      "chatcmpl-stream",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "Qwen4",
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}},
	})
	if err != nil {
		panic(err)
	}
	return "data: " + string(raw) + "\n\n"
}

func sseUsage(prompt, completion, total int) string {
	raw, err := json.Marshal(map[string]any{
		"id":      "chatcmpl-stream",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "Qwen4",
		"choices": []any{},
		"usage":   map[string]any{"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": total},
	})
	if err != nil {
		panic(err)
	}
	return "data: " + string(raw) + "\n\n"
}

func sseToolCall(index int, id, name, arguments string) string {
	call := map[string]any{"index": index}
	call["function"] = map[string]any{"name": name, "arguments": arguments}
	if id != "" {
		call["id"] = id
		call["type"] = "function"
	}
	return sseEventChunk(map[string]any{"tool_calls": []any{call}}, nil)
}

const sseDone = "data: [DONE]\n\n"

func writeTestJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	encoded, err := json.Marshal(value)
	if err != nil {
		return
	}
	_, _ = w.Write(encoded)
}
