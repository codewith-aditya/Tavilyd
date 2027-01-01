package main

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNewSessionIDIsVersion4UUID(t *testing.T) {
	t.Parallel()
	seen := make(map[string]bool, 200)
	for i := 0; i < 200; i++ {
		id := newSessionID()
		if !uuidV4Pattern.MatchString(id) {
			t.Fatalf("newSessionID() = %q, want a version 4 UUID", id)
		}
		if seen[id] {
			t.Fatalf("newSessionID() repeated %q", id)
		}
		seen[id] = true
	}
}

func TestValidSessionID(t *testing.T) {
	t.Parallel()
	valid := []string{"abc", "00000000-0000-4000-8000-000000000000", "sess_1.2:3-4", strings.Repeat("a", 128)}
	for _, id := range valid {
		if !validSessionID(id) {
			t.Errorf("validSessionID(%q) = false, want true", id)
		}
	}
	invalid := []string{"", "has space", "line\r\nbreak", "tab\there", "semi;colon", "quote\"", strings.Repeat("a", 129), "ümlaut"}
	for _, id := range invalid {
		if validSessionID(id) {
			t.Errorf("validSessionID(%q) = true, want false", id)
		}
	}
}

func TestMessageRoundTripPreservesUnknownFields(t *testing.T) {
	t.Parallel()
	input := `{"role":"assistant","content":null,"reasoning_content":"thinking","tool_calls":[{"id":"call_1","type":"function","function":{"name":"search","arguments":"{\"query\":\"x\"}"}}],"refusal":null}`
	var msg message
	if err := json.Unmarshal([]byte(input), &msg); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if msg.Role != "assistant" {
		t.Errorf("role = %q", msg.Role)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "search" {
		t.Fatalf("tool calls = %+v", msg.ToolCalls)
	}
	if got := msg.ToolCalls[0].Function.argsOrObject(); got != `{"query":"x"}` {
		t.Errorf("arguments = %q", got)
	}

	encoded, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var back map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatalf("re-decode: %v", err)
	}
	if string(back["reasoning_content"]) != `"thinking"` {
		t.Errorf("reasoning_content was dropped: %s", encoded)
	}
	if string(back["content"]) != "null" {
		t.Errorf("content = %s, want null", back["content"])
	}
	for _, key := range []string{"role", "tool_calls", "refusal"} {
		if _, ok := back[key]; !ok {
			t.Errorf("%q was dropped: %s", key, encoded)
		}
	}
}

func TestMessageToolResultEncoding(t *testing.T) {
	t.Parallel()
	msg := message{Role: "tool", ToolCallID: "call_9", Content: jsonString(`{"error":"boom"}`)}
	encoded, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var back struct {
		Role       string `json:"role"`
		ToolCallID string `json:"tool_call_id"`
		Content    string `json:"content"`
	}
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if back.Role != "tool" || back.ToolCallID != "call_9" || back.Content != `{"error":"boom"}` {
		t.Errorf("encoded tool message = %s", encoded)
	}
}

func TestDecodeJSONObjectRejectsTrailingData(t *testing.T) {
	t.Parallel()
	var out map[string]json.RawMessage
	if err := decodeJSONObject([]byte(`{"a":1}`), &out); err != nil {
		t.Fatalf("valid object rejected: %v", err)
	}
	if err := decodeJSONObject([]byte(`{"a":1}{"b":2}`), &out); err == nil {
		t.Fatal("two objects accepted")
	}
	if err := decodeJSONObject([]byte(`[]`), &out); err == nil {
		t.Fatal("an array was accepted as a request body")
	}
	if err := decodeJSONObject([]byte(`{"a":`), &out); err == nil {
		t.Fatal("truncated JSON accepted")
	}
}

func TestClipTextDoesNotSplitRunes(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("é", 20) // two bytes per rune
	clipped := clipText(text, 20)
	if !strings.HasPrefix(clipped, "é") {
		t.Fatalf("clipText = %q", clipped)
	}
	if len(clipped) > 20 {
		t.Errorf("clipText returned %d bytes, want at most 20", len(clipped))
	}
	if !utf8.ValidString(clipped) {
		t.Errorf("clipText split a rune: %q", clipped)
	}
	if !strings.Contains(clipped, "truncated") {
		t.Errorf("clipText did not mark the truncation: %q", clipped)
	}
	if clipBytes("abc", 10) != "abc" {
		t.Errorf("clipBytes shortened a string that already fit")
	}
	if clipText("abc", 100) != "abc" {
		t.Errorf("clipText changed a string that already fit")
	}
}

func TestAPIErrorMessage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "tavilyd detail", body: `{"detail":{"error":"max_results must be between 1 and 20","request_id":"r1"}}`, want: "max_results must be between 1 and 20"},
		{name: "openai error", body: `{"error":{"message":"model overloaded","type":"server_error"}}`, want: "model overloaded"},
		{name: "openai string error", body: `{"error":"plain failure"}`, want: "plain failure"},
		{name: "plain text", body: "upstream exploded", want: "upstream exploded"},
		{name: "empty", body: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := apiErrorMessage([]byte(tc.body)); got != tc.want {
				t.Errorf("apiErrorMessage(%q) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
}

func TestToolFunctionArgumentsDecoding(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		raw   string
		want  string
		empty string
	}{
		{name: "string arguments", raw: `"{\"query\":\"go\"}"`, want: `{"query":"go"}`, empty: `{"query":"go"}`},
		{name: "object arguments", raw: `{"query":"go"}`, want: `{"query":"go"}`, empty: `{"query":"go"}`},
		{name: "absent", raw: ``, want: "", empty: "{}"},
		{name: "null", raw: `null`, want: "", empty: "{}"},
		{name: "empty string", raw: `""`, want: "", empty: "{}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			function := toolFunction{Name: "search", Arguments: json.RawMessage(tc.raw)}
			if got := function.args(); got != tc.want {
				t.Errorf("args() = %q, want %q", got, tc.want)
			}
			if got := function.argsOrObject(); got != tc.empty {
				t.Errorf("argsOrObject() = %q, want %q", got, tc.empty)
			}
		})
	}
}

func TestNormalizeToolCallsMintsIDs(t *testing.T) {
	t.Parallel()
	calls := []toolCall{
		{Function: toolFunction{Name: "search"}},
		{ID: "call_keep", Type: "function", Function: toolFunction{Name: "crawl"}},
	}
	normalizeToolCalls(calls)
	if calls[0].ID == "" || !strings.HasPrefix(calls[0].ID, "call_") {
		t.Errorf("a missing id was not generated: %+v", calls[0])
	}
	if calls[0].Type != "function" {
		t.Errorf("type = %q, want function", calls[0].Type)
	}
	if calls[1].ID != "call_keep" {
		t.Errorf("an existing id was replaced: %q", calls[1].ID)
	}
}
