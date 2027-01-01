package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// The wire types below model just enough of the OpenAI chat-completions
// protocol to run a tool loop while carrying everything else through
// untouched. Unknown fields survive in "extras": a proxy that silently drops a
// field it does not model changes what the upstream model sees.

// message is one entry of the chat "messages" array.
type message struct {
	Role       string
	Content    json.RawMessage
	Name       string
	ToolCalls  []toolCall
	ToolCallID string
	extras     map[string]json.RawMessage
}

func (m *message) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return fmt.Errorf("message must be an object: %w", err)
	}
	*m = message{}
	for key, value := range raw {
		switch key {
		case "role":
			if err := json.Unmarshal(value, &m.Role); err != nil {
				return fmt.Errorf("message role must be a string")
			}
			delete(raw, key)
		case "content":
			m.Content = append(json.RawMessage(nil), value...)
			delete(raw, key)
		case "name":
			m.Name = jsonStringValue(value)
			delete(raw, key)
		case "tool_call_id":
			m.ToolCallID = jsonStringValue(value)
			delete(raw, key)
		case "tool_calls":
			if isJSONNull(value) {
				delete(raw, key)
				continue
			}
			if err := json.Unmarshal(value, &m.ToolCalls); err != nil {
				return fmt.Errorf("message tool_calls must be an array")
			}
			delete(raw, key)
		}
	}
	if len(raw) > 0 {
		m.extras = raw
	}
	return nil
}

func (m message) MarshalJSON() ([]byte, error) {
	out := make(map[string]json.RawMessage, len(m.extras)+5)
	for key, value := range m.extras {
		out[key] = value
	}
	out["role"] = jsonString(m.Role)
	if len(m.Content) == 0 {
		out["content"] = json.RawMessage("null")
	} else {
		out["content"] = m.Content
	}
	if m.Name != "" {
		out["name"] = jsonString(m.Name)
	}
	if len(m.ToolCalls) > 0 {
		encoded, err := json.Marshal(m.ToolCalls)
		if err != nil {
			return nil, err
		}
		out["tool_calls"] = encoded
	}
	if m.ToolCallID != "" {
		out["tool_call_id"] = jsonString(m.ToolCallID)
	}
	return json.Marshal(out)
}

// toolCall is one function call requested by the model (response direction).
type toolCall struct {
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function toolFunction `json:"function"`
}

// toolFunction is a call's name and its JSON-encoded argument string.
// Arguments stay raw because a few OpenAI-compatible servers send an object
// where the schema says string; the proxy normalises when it re-encodes.
type toolFunction struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// args returns the argument text carried by this fragment ("" when absent).
func (f toolFunction) args() string {
	if len(f.Arguments) == 0 || isJSONNull(f.Arguments) {
		return ""
	}
	var s string
	if err := json.Unmarshal(f.Arguments, &s); err == nil {
		return s
	}
	// Non-compliant upstream: keep the object text as the argument string.
	return string(f.Arguments)
}

// argsOrObject is args() with "{}" for an absent or empty argument set.
func (f toolFunction) argsOrObject() string {
	if s := f.args(); strings.TrimSpace(s) != "" {
		return s
	}
	return "{}"
}

// toolCallDelta is one tool_calls fragment inside a streamed delta.
type toolCallDelta struct {
	Index    int          `json:"index"`
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function toolFunction `json:"function"`
}

// chatCompletion is the part of a non-streaming upstream response the loop
// reads. The raw bytes are what the client receives, so this is analysis only.
type chatCompletion struct {
	Choices []struct {
		Index        int     `json:"index"`
		Message      message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
}

// upstreamError is the error object an OpenAI-compatible server may return
// instead of a completion, or inside an SSE stream.
type upstreamError struct {
	Message string          `json:"message"`
	Type    string          `json:"type"`
	Code    json.RawMessage `json:"code"`
}

func (e *upstreamError) text() string {
	if e == nil {
		return ""
	}
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = strings.TrimSpace(e.Type)
	}
	if msg == "" && len(e.Code) > 0 && !isJSONNull(e.Code) {
		msg = "upstream error " + string(e.Code)
	}
	if msg == "" {
		msg = "upstream reported an error"
	}
	return msg
}

// upstreamChunk is one SSE payload from the upstream stream.
type upstreamChunk struct {
	Usage   json.RawMessage `json:"usage"`
	Error   *upstreamError  `json:"error"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string          `json:"role"`
			Content          json.RawMessage `json:"content"`
			ReasoningContent string          `json:"reasoning_content"`
			ToolCalls        []toolCallDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
}

// usageObject is the token accounting OpenAI reports, summed over tool rounds.
type usageObject struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

func (u *usageObject) add(other usageObject) {
	u.PromptTokens += other.PromptTokens
	u.CompletionTokens += other.CompletionTokens
	u.TotalTokens += other.TotalTokens
}

// sseChunk is one chunk the proxy writes to its own client.
type sseChunk struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []sseChoice  `json:"choices"`
	Usage   *usageObject `json:"usage,omitempty"`
}

type sseChoice struct {
	Index        int      `json:"index"`
	Delta        sseDelta `json:"delta"`
	FinishReason *string  `json:"finish_reason"`
}

type sseDelta struct {
	Role             string        `json:"role,omitempty"`
	Content          *string       `json:"content,omitempty"`
	ReasoningContent *string       `json:"reasoning_content,omitempty"`
	ToolCalls        []outToolCall `json:"tool_calls,omitempty"`
}

type outToolCall struct {
	Index    int         `json:"index"`
	ID       string      `json:"id,omitempty"`
	Type     string      `json:"type,omitempty"`
	Function outFunction `json:"function"`
}

type outFunction struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments"`
}

// apiError is the OpenAI error envelope. param and code are always present
// (null when unused) because some SDKs read them unconditionally.
type apiError struct {
	Error apiErrorDetail `json:"error"`
}

type apiErrorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Param   any    `json:"param"`
	Code    any    `json:"code"`
}

func newAPIError(message, typ string, code any) apiError {
	return apiError{Error: apiErrorDetail{Message: message, Type: typ, Code: code}}
}

// sessionIDPattern is the set of characters a session id may contain. The value
// travels in a JSON body and in an HTTP header, so anything else (control
// characters in particular) is replaced by a fresh UUID instead of forwarded.
func validSessionID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == ':':
		default:
			return false
		}
	}
	return true
}

var idFallback atomic.Uint64

// newSessionID returns a random RFC 4122 version 4 UUID.
func newSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail in practice; a mixed time/pid/counter hash
		// keeps the proxy answering (and still unique) if it ever does.
		sum := sha256.Sum256(fmt.Appendf(nil, "%d/%d/%d", time.Now().UnixNano(), os.Getpid(), idFallback.Add(1)))
		copy(b[:], sum[:16])
	}
	return formatUUID(b)
}

func formatUUID(b [16]byte) string {
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// newToolCallID mints an id for an upstream tool call that arrived without one.
// The tool result must carry the same id back.
func newToolCallID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		sum := sha256.Sum256(fmt.Appendf(nil, "call/%d/%d", time.Now().UnixNano(), idFallback.Add(1)))
		copy(b[:], sum[:12])
	}
	return "call_" + fmt.Sprintf("%x", b[:])
}

// randomHex returns n random bytes as hex.
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		sum := sha256.Sum256(fmt.Appendf(nil, "hex/%d/%d", time.Now().UnixNano(), idFallback.Add(1)))
		copy(b, sum[:])
	}
	return hex.EncodeToString(b)
}

func jsonString(s string) json.RawMessage {
	b, err := json.Marshal(s)
	if err != nil {
		// json.Marshal of a string cannot fail; keep the type honest anyway.
		return json.RawMessage(`""`)
	}
	return b
}

func jsonStringValue(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// decodeJSONObject decodes exactly one JSON object and rejects trailing data.
func decodeJSONObject(body []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("body must be a JSON object: %w", err)
	}
	var trailing json.RawMessage
	switch err := dec.Decode(&trailing); {
	case err == nil:
		return fmt.Errorf("body must contain exactly one JSON object")
	case !errors.Is(err, io.EOF):
		return fmt.Errorf("body must contain exactly one JSON object: %w", err)
	}
	return nil
}

// clipBytes shortens s to at most n bytes without splitting a UTF-8 rune.
func clipBytes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && cut < len(s) && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut]
}

// clipText is clipBytes plus a marker, for anything a human or a model reads.
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const marker = " …[truncated]"
	if n <= len(marker) {
		return clipBytes(s, n)
	}
	return clipBytes(s, n-len(marker)) + marker
}

// truncateMessage keeps upstream error text short enough to log and to return.
func truncateMessage(s string) string {
	return strings.TrimSpace(clipText(strings.TrimSpace(s), 600))
}
