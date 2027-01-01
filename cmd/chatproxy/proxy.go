package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"
)

// maxSSELineBytes bounds one line of an upstream event stream. A tool-call
// argument blob can be large, a broken server can send one endless line.
const maxSSELineBytes = 4 << 20

// userAgent identifies the proxy to tavilyd and to the upstream model server.
var userAgent = "tavilyd-chatproxy/" + buildVersion

// proxy is one chat gateway instance: configuration, clients and routes. Every
// field is set before the listener starts and read-only afterwards, so handlers
// need no locking.
type proxy struct {
	cfg     Config
	log     *slog.Logger
	client  *http.Client
	tools   *toolRunner
	started time.Time
	now     func() time.Time
}

func newProxy(cfg Config, log *slog.Logger) *proxy {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
		// SSE must not be buffered by a transparent gzip reader.
		DisableCompression: true,
	}
	client := &http.Client{Transport: transport}
	return &proxy{
		cfg:     cfg,
		log:     log,
		client:  client,
		tools:   &toolRunner{cfg: cfg, client: client, log: log},
		started: time.Now(),
		now:     time.Now,
	}
}

// handler returns the complete routing table of the chat proxy.
func (p *proxy) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", p.handleChat)
	mux.HandleFunc("POST /chat/completions", p.handleChat)
	mux.HandleFunc("GET /v1/models", p.handleModels)
	mux.HandleFunc("GET /models", p.handleModels)
	mux.HandleFunc("GET /healthz", p.handleHealth)
	mux.HandleFunc("/", p.handleNotFound)
	return p.withRequestLog(mux)
}

// withRequestLog writes one access-log line per request. It never logs headers
// or bodies, so a credential cannot reach the log through it.
func (p *proxy) withRequestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		level := slog.LevelInfo
		if r.URL.Path == "/healthz" {
			level = slog.LevelDebug
		}
		p.log.Log(r.Context(), level, "http.request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", time.Since(started).Milliseconds(),
			"session_id", rec.Header().Get("X-Session-Id"),
			"remote", r.RemoteAddr,
		)
	})
}

// statusRecorder remembers the status code for the access log. Unwrap keeps
// http.ResponseController working for the SSE flusher.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusRecorder) WriteHeader(status int) {
	if s.wrote {
		return
	}
	s.wrote = true
	s.status = status
	s.ResponseWriter.WriteHeader(status)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wrote {
		s.WriteHeader(http.StatusOK)
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (p *proxy) handleNotFound(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/chat/completions", "/chat/completions":
		w.Header().Set("Allow", "POST")
		writeAPIError(w, http.StatusMethodNotAllowed, "this route only answers POST", "invalid_request_error", "method_not_allowed")
	case "/v1/models", "/models", "/healthz":
		w.Header().Set("Allow", "GET")
		writeAPIError(w, http.StatusMethodNotAllowed, "this route only answers GET", "invalid_request_error", "method_not_allowed")
	default:
		writeAPIError(w, http.StatusNotFound, "unknown route: use POST /v1/chat/completions, GET /v1/models or GET /healthz", "invalid_request_error", "unknown_route")
	}
}

// handleHealth is the unauthenticated probe. It reports configuration, never
// the URLs or keys themselves.
func (p *proxy) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"version":    buildVersion,
		"model":      p.cfg.UpstreamModel,
		"auth":       p.cfg.AuthEnabled(),
		"tools":      gatewayToolNames,
		"max_rounds": p.cfg.MaxRounds,
		"timeout":    p.cfg.Timeout.String(),
	})
}

// handleModels answers the model list a client needs before it can chat. This
// proxy serves exactly one upstream model, so the list is that model.
func (p *proxy) handleModels(w http.ResponseWriter, r *http.Request) {
	if !p.authorized(r) {
		p.writeUnauthorized(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data": []map[string]any{{
			"id":       p.cfg.UpstreamModel,
			"object":   "model",
			"created":  p.started.Unix(),
			"owned_by": "tavilyd-chatproxy",
		}},
	})
}

// handleChat is the gateway: authenticate, bound the body, then run the tool
// loop in streaming or non-streaming mode.
func (p *proxy) handleChat(w http.ResponseWriter, r *http.Request) {
	started := p.now()
	if !p.authorized(r) {
		p.writeUnauthorized(w)
		return
	}
	if !jsonContentType(r) {
		writeAPIError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json", "invalid_request_error", "unsupported_media_type")
		return
	}

	body, err := readRequestBody(w, r, p.cfg.MaxBodyBytes)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeAPIError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("the request body exceeds the configured limit of %d bytes", p.cfg.MaxBodyBytes),
				"invalid_request_error", "request_too_large")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "reading the request body failed", "invalid_request_error", "invalid_request")
		return
	}

	req, err := parseChatRequest(body)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "invalid_request")
		return
	}
	session := resolveSession(req, r)
	w.Header().Set("X-Session-Id", session)

	ctx, cancel := context.WithTimeout(r.Context(), p.cfg.Timeout)
	defer cancel()

	var (
		rounds int
		runErr error
	)
	if req.stream {
		rounds, runErr = p.streamChat(ctx, w, req, session)
	} else {
		rounds, runErr = p.completeChat(ctx, w, req, session)
		if runErr != nil {
			p.fail(w, runErr)
		}
	}

	fields := []any{
		"session_id", session,
		"stream", req.stream,
		"rounds", rounds,
		"duration_ms", time.Since(started).Milliseconds(),
	}
	if runErr != nil {
		fields = append(fields, "error", truncateMessage(p.cfg.redact(runErr.Error())))
	}
	p.log.Info("chat.completions", fields...)
}

func (p *proxy) writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="chatproxy"`)
	writeAPIError(w, http.StatusUnauthorized,
		"a gateway key is required: send Authorization: Bearer <key> or X-Api-Key: <key>",
		"authentication_error", "invalid_api_key")
}

// authorized checks the optional gateway key. When CHATPROXY_AUTH_KEYS is empty
// every caller is allowed; upstream credentials are never accepted here.
func (p *proxy) authorized(r *http.Request) bool {
	if !p.cfg.AuthEnabled() {
		return true
	}
	key := bearerToken(r)
	if key == "" {
		return false
	}
	matched := 0
	for _, candidate := range p.cfg.AuthKeys {
		matched |= subtle.ConstantTimeCompare([]byte(key), []byte(candidate))
	}
	return matched == 1
}

func bearerToken(r *http.Request) string {
	if header := r.Header.Get("Authorization"); header != "" {
		scheme, token, ok := strings.Cut(header, " ")
		if !ok || !strings.EqualFold(scheme, "bearer") {
			return ""
		}
		return strings.TrimSpace(token)
	}
	return strings.TrimSpace(r.Header.Get("X-Api-Key"))
}

func jsonContentType(r *http.Request) bool {
	raw := r.Header.Get("Content-Type")
	if strings.TrimSpace(raw) == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return false
	}
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

// readRequestBody reads at most limit bytes, so an oversized body is rejected
// before it is decoded.
func readRequestBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, errBodyTooLarge
		}
		return nil, err
	}
	return body, nil
}

// chatRequest is the caller's request: the fields the loop rewrites plus every
// other top-level field, untouched.
type chatRequest struct {
	fields     map[string]json.RawMessage
	messages   []message
	tools      []json.RawMessage
	toolChoice json.RawMessage
	stream     bool
	sessionID  string
}

func parseChatRequest(body []byte) (*chatRequest, error) {
	req := &chatRequest{}
	if err := decodeJSONObject(body, &req.fields); err != nil {
		return nil, err
	}

	raw, ok := req.fields["messages"]
	if !ok || isJSONNull(raw) {
		return nil, errors.New("messages is required")
	}
	if err := json.Unmarshal(raw, &req.messages); err != nil {
		return nil, errors.New("messages must be an array of message objects")
	}
	if len(req.messages) == 0 {
		return nil, errors.New("messages must not be empty")
	}
	for i := range req.messages {
		if strings.TrimSpace(req.messages[i].Role) == "" {
			return nil, fmt.Errorf("messages[%d].role is required", i)
		}
	}

	if raw, ok := req.fields["tools"]; ok && !isJSONNull(raw) {
		if err := json.Unmarshal(raw, &req.tools); err != nil {
			return nil, errors.New("tools must be an array of tool definitions")
		}
	}
	if raw, ok := req.fields["tool_choice"]; ok && !isJSONNull(raw) {
		req.toolChoice = raw
	}
	if raw, ok := req.fields["stream"]; ok && !isJSONNull(raw) {
		if err := json.Unmarshal(raw, &req.stream); err != nil {
			return nil, errors.New("stream must be a boolean")
		}
	}
	if raw, ok := req.fields["session_id"]; ok {
		req.sessionID = strings.TrimSpace(jsonStringValue(raw))
		// session_id is a gateway field, not part of the OpenAI schema: the
		// upstream must never see it.
		delete(req.fields, "session_id")
	}
	return req, nil
}

// resolveSession picks the session id: the request body first, then the
// X-Session-Id header, then a fresh UUID. A value that is not a safe identifier
// (control characters, spaces, over 128 bytes) is replaced rather than
// forwarded, because it also travels in an HTTP header.
func resolveSession(req *chatRequest, r *http.Request) string {
	if validSessionID(req.sessionID) {
		return req.sessionID
	}
	if id := strings.TrimSpace(r.Header.Get("X-Session-Id")); validSessionID(id) {
		return id
	}
	return newSessionID()
}

// buildRequestBody assembles the upstream body: the caller's fields, the
// configured model, the running message list and the tool plan.
//
// round is the zero-based tool round. The caller's tool_choice is forwarded on
// the first round only: a client that forces one tool has asked for that call
// once, and re-sending the same instruction after the gateway executed it would
// make the model repeat itself until the round cap.
func (p *proxy) buildRequestBody(req *chatRequest, messages []message, plan toolPlan, round int, stream bool) ([]byte, error) {
	final := round >= p.cfg.MaxRounds
	fields := make(map[string]json.RawMessage, len(req.fields)+5)
	for key, value := range req.fields {
		fields[key] = value
	}
	fields["model"] = jsonString(p.cfg.UpstreamModel)

	encodedMessages, err := json.Marshal(messages)
	if err != nil {
		return nil, fmt.Errorf("encode messages: %w", err)
	}
	fields["messages"] = encodedMessages

	if len(plan.tools) > 0 {
		encodedTools, err := json.Marshal(plan.tools)
		if err != nil {
			return nil, fmt.Errorf("encode tools: %w", err)
		}
		fields["tools"] = encodedTools
		// The caller's tool_choice was copied in above; re-decide it per round.
		delete(fields, "tool_choice")
		switch {
		case final:
			// The last round asks for an answer, not another search.
			fields["tool_choice"] = json.RawMessage(`"none"`)
		case round == 0 && len(req.toolChoice) > 0:
			fields["tool_choice"] = req.toolChoice
		}
	}
	if stream {
		fields["stream"] = json.RawMessage("true")
	} else {
		delete(fields, "stream")
	}
	return json.Marshal(fields)
}

// postUpstream sends one chat-completions request. A non-200 answer is returned
// to the caller with its body unread so it can be parsed into an error.
func (p *proxy) postUpstream(ctx context.Context, body []byte, stream bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.UpstreamBaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("User-Agent", userAgent)
	if p.cfg.UpstreamAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.UpstreamAPIKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, &upstreamTransportError{err: err}
	}
	return resp, nil
}

// chatResult is one analysed non-streaming upstream answer.
type chatResult struct {
	raw     []byte
	message message
}

func (r *chatResult) calls() []toolCall { return r.message.ToolCalls }

// assistantMessage is the message appended to the running conversation before
// the tool results: the model's own turn, ids normalised.
func (r *chatResult) assistantMessage() message {
	msg := r.message
	msg.Role = "assistant"
	if len(msg.Content) == 0 || bytes.Equal(bytes.TrimSpace(msg.Content), []byte(`""`)) {
		msg.Content = json.RawMessage("null")
	}
	return msg
}

// primary returns the choice the loop reasons about: index 0 when present,
// otherwise the first one.
func (c chatCompletion) primary() (message, bool) {
	for _, choice := range c.Choices {
		if choice.Index == 0 {
			return choice.Message, true
		}
	}
	if len(c.Choices) > 0 {
		return c.Choices[0].Message, true
	}
	return message{}, false
}

// callChat performs one non-streaming completion round.
func (p *proxy) callChat(ctx context.Context, body []byte) (*chatResult, error) {
	resp, err := p.postUpstream(ctx, body, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := readLimited(resp.Body, p.cfg.MaxUpstreamBytes)
	if err != nil {
		return nil, &upstreamReadError{err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &upstreamStatusError{Status: resp.StatusCode, Message: apiErrorMessage(raw)}
	}

	var completion chatCompletion
	if err := json.Unmarshal(raw, &completion); err != nil {
		return nil, &invalidUpstreamError{msg: "the upstream answer is not a chat completion object"}
	}
	msg, ok := completion.primary()
	if !ok {
		return nil, &invalidUpstreamError{msg: "the upstream answer contained no choices"}
	}
	normalizeToolCalls(msg.ToolCalls)
	return &chatResult{raw: raw, message: msg}, nil
}

// completeChat runs the tool loop for a non-streaming request. It returns an
// error only if it has written nothing, so the caller can still choose a status.
func (p *proxy) completeChat(ctx context.Context, w http.ResponseWriter, req *chatRequest, session string) (int, error) {
	plan := planTools(req.tools)
	messages := append([]message(nil), req.messages...)

	rounds := 0
	for {
		final := rounds >= p.cfg.MaxRounds
		body, err := p.buildRequestBody(req, messages, plan, rounds, false)
		if err != nil {
			return rounds, &badRequestError{err: err}
		}
		result, err := p.callChat(ctx, body)
		if err != nil {
			return rounds, err
		}

		gatewayCalls, clientCalls := splitToolCalls(result.calls(), plan)
		if final || len(gatewayCalls) == 0 {
			writeJSONBody(w, result.raw)
			return rounds, nil
		}

		results := p.runTools(ctx, gatewayCalls, session)
		messages = append(messages, result.assistantMessage())
		messages = append(messages, toolMessages(results)...)
		rounds++

		if len(clientCalls) > 0 {
			// The client's own tool calls are the only ones it can answer, so
			// the response carries those and the gateway results stay here.
			rewritten, err := rewriteToolCalls(result.raw, clientCalls)
			if err != nil {
				return rounds, err
			}
			writeJSONBody(w, rewritten)
			return rounds, nil
		}
	}
}

// streamChat runs the tool loop for a streaming request. It reports every
// failure to the client itself: as an SSE error event once the stream started,
// as a normal JSON error before that.
func (p *proxy) streamChat(ctx context.Context, w http.ResponseWriter, req *chatRequest, session string) (int, error) {
	plan := planTools(req.tools)
	sink := newSSEWriter(w, p.cfg.UpstreamModel)
	messages := append([]message(nil), req.messages...)

	var (
		totalUsage usageObject
		hasUsage   bool
	)
	rounds := 0
	for {
		final := rounds >= p.cfg.MaxRounds
		body, err := p.buildRequestBody(req, messages, plan, rounds, true)
		if err != nil {
			return rounds, p.reportStreamError(sink, &badRequestError{err: err})
		}
		resp, err := p.postUpstream(ctx, body, true)
		if err != nil {
			return rounds, p.reportStreamError(sink, err)
		}
		if resp.StatusCode != http.StatusOK {
			raw, _ := readLimited(resp.Body, 64<<10)
			_ = resp.Body.Close()
			return rounds, p.reportStreamError(sink, &upstreamStatusError{Status: resp.StatusCode, Message: apiErrorMessage(raw)})
		}

		result, err := p.pumpStream(ctx, resp.Body, sink, plan, !final)
		_ = resp.Body.Close()
		if err != nil {
			return rounds, p.reportStreamError(sink, err)
		}
		if result.hasUsage {
			// Token accounting covers every round the client's one stream needed.
			totalUsage.add(result.usage)
			hasUsage = true
		}

		gatewayCalls, clientCalls := splitToolCalls(result.toolCalls, plan)
		if final || len(gatewayCalls) == 0 {
			result.usage, result.hasUsage = totalUsage, hasUsage
			if err := sink.finish(result); err != nil {
				return rounds, err
			}
			return rounds, nil
		}

		results := p.runTools(ctx, gatewayCalls, session)
		messages = append(messages, result.assistantMessage())
		messages = append(messages, toolMessages(results)...)
		rounds++

		if len(clientCalls) > 0 {
			result.finishReason = "tool_calls"
			result.usage, result.hasUsage = totalUsage, hasUsage
			if err := sink.finish(result); err != nil {
				return rounds, err
			}
			return rounds, nil
		}
	}
}

// reportStreamError writes the failure to the client and returns the error for
// the log: JSON before the stream started, an SSE error event after.
func (p *proxy) reportStreamError(sink *sseWriter, err error) error {
	if !sink.started {
		status, typ, code, message := p.classify(err)
		writeAPIError(sink.w, status, message, typ, code)
		return err
	}
	_, typ, code, message := p.classify(err)
	sink.fail(message, typ, code)
	return err
}

// runTools executes the gateway calls in parallel and keeps the original order,
// because the tool messages must line up with the assistant's tool_calls.
func (p *proxy) runTools(ctx context.Context, calls []toolCall, session string) []toolResult {
	results := make([]toolResult, len(calls))
	var wg sync.WaitGroup
	for i := range calls {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = p.tools.run(ctx, calls[i], session)
		}(i)
	}
	wg.Wait()
	return results
}

func toolMessages(results []toolResult) []message {
	out := make([]message, 0, len(results))
	for _, res := range results {
		out = append(out, message{
			Role:       "tool",
			ToolCallID: res.CallID,
			Content:    jsonString(res.Content),
		})
	}
	return out
}

// rewriteToolCalls replaces the assistant message's tool_calls with the calls
// the client can execute, leaving the rest of the upstream answer as it arrived.
func rewriteToolCalls(raw []byte, keep []toolCall) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, &invalidUpstreamError{msg: "the upstream answer is not a JSON object"}
	}
	var choices []map[string]json.RawMessage
	if err := json.Unmarshal(fields["choices"], &choices); err != nil || len(choices) == 0 {
		return nil, &invalidUpstreamError{msg: "the upstream answer contained no choices"}
	}
	index := -1
	for i, choice := range choices {
		var idx int
		if encoded, ok := choice["index"]; ok {
			_ = json.Unmarshal(encoded, &idx)
		}
		if idx == 0 {
			index = i
			break
		}
	}
	if index < 0 {
		index = 0
	}
	var assistant map[string]json.RawMessage
	if err := json.Unmarshal(choices[index]["message"], &assistant); err != nil {
		return nil, &invalidUpstreamError{msg: "the upstream answer has no assistant message"}
	}
	encodedCalls, err := json.Marshal(keep)
	if err != nil {
		return nil, fmt.Errorf("encode tool calls: %w", err)
	}
	assistant["tool_calls"] = encodedCalls
	if _, ok := assistant["content"]; !ok {
		assistant["content"] = json.RawMessage("null")
	}
	encodedMessage, err := json.Marshal(assistant)
	if err != nil {
		return nil, fmt.Errorf("encode assistant message: %w", err)
	}
	choices[index]["message"] = encodedMessage
	choices[index]["finish_reason"] = json.RawMessage(`"tool_calls"`)

	encodedChoices, err := json.Marshal(choices)
	if err != nil {
		return nil, fmt.Errorf("encode choices: %w", err)
	}
	fields["choices"] = encodedChoices
	return json.Marshal(fields)
}

// streamResult is what one analysed upstream stream produced.
type streamResult struct {
	content      string
	toolCalls    []toolCall
	finishReason string
	usage        usageObject
	hasUsage     bool
}

func (r *streamResult) assistantMessage() message {
	msg := message{Role: "assistant"}
	if r.content == "" {
		msg.Content = json.RawMessage("null")
	} else {
		msg.Content = jsonString(r.content)
	}
	if len(r.toolCalls) > 0 {
		msg.ToolCalls = r.toolCalls
	}
	return msg
}

type callOwner int

const (
	ownerUnknown callOwner = iota
	ownerGateway
	ownerClient
)

// pendingCall accumulates one streamed tool call across its deltas.
type pendingCall struct {
	index    int
	id       string
	typ      string
	name     string
	args     strings.Builder
	owner    callOwner
	outIndex int
	sentName bool
	buffered []toolCallDelta
}

func (c *pendingCall) toolCall() toolCall {
	call := toolCall{
		ID:       c.id,
		Type:     c.typ,
		Function: toolFunction{Name: c.name, Arguments: jsonString(c.args.String())},
	}
	if call.Type == "" {
		call.Type = "function"
	}
	return call
}

// applyToolDelta folds one fragment into a call. A fragment whose name is not
// known yet is buffered: the proxy cannot decide whether to intercept or
// forward it until the model names the function.
func (p *proxy) applyToolDelta(sink *sseWriter, call *pendingCall, delta toolCallDelta, plan toolPlan, intercept bool) error {
	if delta.ID != "" {
		call.id = delta.ID
	}
	if delta.Type != "" {
		call.typ = delta.Type
	}
	if name := strings.TrimSpace(delta.Function.Name); name != "" {
		call.name = name
	}
	call.args.WriteString(delta.Function.args())

	if call.owner == ownerUnknown {
		call.buffered = append(call.buffered, delta)
		if call.name == "" {
			return nil
		}
		if intercept && plan.gateway[call.name] {
			call.owner = ownerGateway
			call.buffered = nil
			return nil
		}
		call.owner = ownerClient
		return flushBuffered(sink, call)
	}
	if call.owner == ownerClient {
		return sink.toolCallFragment(call, delta)
	}
	return nil
}

// pumpStream reads one upstream SSE stream: text deltas go to the client
// immediately, gateway tool calls are swallowed and accumulated, client tool
// calls are forwarded.
func (p *proxy) pumpStream(ctx context.Context, body io.Reader, sink *sseWriter, plan toolPlan, intercept bool) (streamResult, error) {
	var result streamResult
	pending := make(map[int]*pendingCall)
	var order []int

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 32<<10), maxSSELineBytes)

	var total int64
	done := false
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		line := scanner.Text()
		total += int64(len(line)) + 1
		if total > p.cfg.MaxUpstreamBytes {
			return result, &upstreamReadError{err: errBodyTooLarge}
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ":") {
			continue
		}
		payload, ok := strings.CutPrefix(trimmed, "data:")
		if !ok {
			continue // event:, id: and retry: carry nothing the proxy needs
		}
		payload = strings.TrimSpace(payload)
		switch payload {
		case "":
			continue
		case "[DONE]":
			done = true
		}
		if done {
			break
		}

		var chunk upstreamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return result, &invalidUpstreamError{msg: "the upstream stream sent a payload that is not JSON"}
		}
		if chunk.Error != nil {
			return result, &upstreamStreamError{msg: chunk.Error.text()}
		}
		if len(chunk.Usage) > 0 && !isJSONNull(chunk.Usage) {
			var usage usageObject
			if err := json.Unmarshal(chunk.Usage, &usage); err == nil {
				result.usage.add(usage)
				result.hasUsage = true
			}
		}

		for _, choice := range chunk.Choices {
			if choice.Index != 0 {
				// n>1 is outside the loop: forward its text with its own index,
				// never intercept it.
				if text := jsonStringValue(choice.Delta.Content); text != "" {
					if err := sink.contentAt(choice.Index, text); err != nil {
						return result, err
					}
				}
				continue
			}
			if choice.Delta.Role != "" {
				if err := sink.role(); err != nil {
					return result, err
				}
			}
			if text := jsonStringValue(choice.Delta.Content); text != "" {
				result.content += text
				if err := sink.content(text); err != nil {
					return result, err
				}
			}
			if reasoning := choice.Delta.ReasoningContent; reasoning != "" {
				if err := sink.reasoning(reasoning); err != nil {
					return result, err
				}
			}
			for _, delta := range choice.Delta.ToolCalls {
				call, ok := pending[delta.Index]
				if !ok {
					call = &pendingCall{index: delta.Index, outIndex: -1}
					pending[delta.Index] = call
					order = append(order, delta.Index)
				}
				if err := p.applyToolDelta(sink, call, delta, plan, intercept); err != nil {
					return result, err
				}
			}
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				result.finishReason = *choice.FinishReason
			}
		}
	}

	if err := scanner.Err(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, ctxErr
		}
		return result, &invalidUpstreamError{msg: "reading the upstream stream failed"}
	}
	// Some servers close the stream without [DONE]; a finish_reason is enough.
	if !done && result.finishReason == "" {
		return result, &invalidUpstreamError{msg: "the upstream stream ended before the final chunk"}
	}

	for _, index := range order {
		call := pending[index]
		if call.owner == ownerUnknown {
			// A call the model never named cannot be routed; hand it to the
			// client so it is at least visible, and stop the loop.
			call.owner = ownerClient
			if err := flushBuffered(sink, call); err != nil {
				return result, err
			}
			continue
		}
		if call.name == "" {
			continue
		}
		result.toolCalls = append(result.toolCalls, call.toolCall())
	}
	normalizeToolCalls(result.toolCalls)
	return result, nil
}

func flushBuffered(sink *sseWriter, call *pendingCall) error {
	buffered := call.buffered
	call.buffered = nil
	for _, fragment := range buffered {
		if err := sink.toolCallFragment(call, fragment); err != nil {
			return err
		}
	}
	return nil
}

// sseWriter owns the client-facing event stream: a stable completion id across
// tool rounds, one role delta, then text, tool calls and the final chunk.
type sseWriter struct {
	w             http.ResponseWriter
	rc            *http.ResponseController
	id            string
	created       int64
	model         string
	started       bool
	roleSent      bool
	nextToolIndex int
}

func newSSEWriter(w http.ResponseWriter, model string) *sseWriter {
	return &sseWriter{
		w:       w,
		rc:      http.NewResponseController(w),
		id:      "chatcmpl-" + randomHex(12),
		created: time.Now().Unix(),
		model:   model,
	}
}

func (s *sseWriter) begin() error {
	if s.started {
		return nil
	}
	header := s.w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache, no-transform")
	header.Set("X-Accel-Buffering", "no")
	s.w.WriteHeader(http.StatusOK)
	s.started = true
	return s.flush()
}

func (s *sseWriter) flush() error {
	if err := s.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

func (s *sseWriter) newChunk(delta sseDelta, finish *string) sseChunk {
	return s.newChunkAt(0, delta, finish)
}

func (s *sseWriter) newChunkAt(index int, delta sseDelta, finish *string) sseChunk {
	return sseChunk{
		ID:      s.id,
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []sseChoice{{Index: index, Delta: delta, FinishReason: finish}},
	}
}

func (s *sseWriter) write(chunk sseChunk) error {
	if err := s.begin(); err != nil {
		return err
	}
	encoded, err := json.Marshal(chunk)
	if err != nil {
		return fmt.Errorf("encode chunk: %w", err)
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", encoded); err != nil {
		return err
	}
	return s.flush()
}

func (s *sseWriter) role() error {
	if s.roleSent {
		return nil
	}
	s.roleSent = true
	empty := ""
	return s.write(s.newChunk(sseDelta{Role: "assistant", Content: &empty}, nil))
}

func (s *sseWriter) content(text string) error {
	if err := s.role(); err != nil {
		return err
	}
	return s.write(s.newChunk(sseDelta{Content: &text}, nil))
}

// contentAt forwards a text delta that belongs to a choice other than the one
// the tool loop drives, keeping its index so the client can tell them apart.
func (s *sseWriter) contentAt(index int, text string) error {
	if err := s.role(); err != nil {
		return err
	}
	return s.write(s.newChunkAt(index, sseDelta{Content: &text}, nil))
}

func (s *sseWriter) reasoning(text string) error {
	if err := s.role(); err != nil {
		return err
	}
	return s.write(s.newChunk(sseDelta{ReasoningContent: &text}, nil))
}

// toolCallFragment forwards one fragment of a client-owned tool call, with the
// index renumbered so the client never sees the gaps left by intercepted calls.
func (s *sseWriter) toolCallFragment(call *pendingCall, delta toolCallDelta) error {
	if call.outIndex < 0 {
		call.outIndex = s.nextToolIndex
		s.nextToolIndex++
	}
	out := outToolCall{
		Index:    call.outIndex,
		Function: outFunction{Arguments: delta.Function.args()},
	}
	if !call.sentName {
		out.ID = call.id
		out.Type = call.typ
		if out.Type == "" {
			out.Type = "function"
		}
		out.Function.Name = call.name
		call.sentName = true
	}
	if err := s.role(); err != nil {
		return err
	}
	return s.write(s.newChunk(sseDelta{ToolCalls: []outToolCall{out}}, nil))
}

// finish writes the final chunk, the optional usage chunk and [DONE].
func (s *sseWriter) finish(result streamResult) error {
	reason := result.finishReason
	if reason == "" {
		reason = "stop"
	}
	if err := s.role(); err != nil {
		return err
	}
	if err := s.write(s.newChunk(sseDelta{}, &reason)); err != nil {
		return err
	}
	if result.hasUsage {
		usage := result.usage
		if err := s.write(sseChunk{
			ID:      s.id,
			Object:  "chat.completion.chunk",
			Created: s.created,
			Model:   s.model,
			Choices: []sseChoice{},
			Usage:   &usage,
		}); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(s.w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	return s.flush()
}

// fail reports a mid-stream failure as an error event. It is best effort: the
// client may already be gone, and nothing can be written after this point.
func (s *sseWriter) fail(message, typ string, code any) {
	if !s.started {
		return
	}
	encoded, err := json.Marshal(newAPIError(message, typ, code))
	if err != nil {
		return
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", encoded); err != nil {
		return
	}
	if _, err := io.WriteString(s.w, "data: [DONE]\n\n"); err != nil {
		return
	}
	_ = s.flush()
}

// fail classifies an error and writes the OpenAI error envelope with a status
// chosen for it. Nothing that reaches the client carries a credential.
func (p *proxy) fail(w http.ResponseWriter, err error) {
	status, typ, code, message := p.classify(err)
	writeAPIError(w, status, message, typ, code)
}

// classify maps an internal error onto an HTTP status and the OpenAI error
// fields. The message is always redacted and truncated.
func (p *proxy) classify(err error) (status int, typ string, code string, message string) {
	var bad *badRequestError
	if errors.As(err, &bad) {
		return http.StatusBadRequest, "invalid_request_error", "invalid_request", truncateMessage(p.cfg.redact(bad.Error()))
	}
	var statusErr *upstreamStatusError
	if errors.As(err, &statusErr) {
		switch {
		case statusErr.Status == http.StatusUnauthorized || statusErr.Status == http.StatusForbidden:
			return http.StatusBadGateway, "upstream_error", "upstream_auth_failed",
				"the upstream model rejected the gateway credentials"
		case statusErr.Status == http.StatusTooManyRequests:
			return http.StatusTooManyRequests, "rate_limit_error", "upstream_rate_limited",
				"the upstream model is rate limiting this gateway"
		case statusErr.Status >= 400 && statusErr.Status < 500:
			return statusErr.Status, "upstream_error", "upstream_rejected",
				truncateMessage(p.cfg.redact("the upstream model rejected the request: " + statusErr.Message))
		default:
			return http.StatusBadGateway, "upstream_error", "upstream_unavailable",
				truncateMessage(p.cfg.redact("the upstream model failed: " + statusErr.Message))
		}
	}
	var readErr *upstreamReadError
	if errors.As(err, &readErr) {
		if errors.Is(readErr.err, errBodyTooLarge) {
			return http.StatusBadGateway, "upstream_error", "upstream_response_too_large",
				"the upstream answer exceeded the gateway size limit"
		}
		return http.StatusBadGateway, "upstream_error", "upstream_unavailable", "reading the upstream answer failed"
	}
	var invalid *invalidUpstreamError
	if errors.As(err, &invalid) {
		return http.StatusBadGateway, "upstream_error", "invalid_upstream_response", truncateMessage(invalid.Error())
	}
	var streamErr *upstreamStreamError
	if errors.As(err, &streamErr) {
		return http.StatusBadGateway, "upstream_error", "upstream_stream_error",
			truncateMessage(p.cfg.redact("the upstream model reported an error: " + streamErr.msg))
	}
	var transport *upstreamTransportError
	if errors.As(err, &transport) {
		if errors.Is(err, context.DeadlineExceeded) {
			return http.StatusGatewayTimeout, "timeout_error", "upstream_timeout",
				"the gateway timed out before the model answered"
		}
		return http.StatusBadGateway, "upstream_error", "upstream_unreachable",
			"the upstream model could not be reached"
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "timeout_error", "gateway_timeout",
			"the gateway timed out before the model finished"
	case errors.Is(err, context.Canceled):
		return 499, "timeout_error", "client_closed", "the client closed the request"
	}
	return http.StatusBadGateway, "api_error", "gateway_error",
		truncateMessage(p.cfg.redact("the chat gateway failed: " + err.Error()))
}

// upstreamStatusError is a non-200 answer from the model server.
type upstreamStatusError struct {
	Status  int
	Message string
}

func (e *upstreamStatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("upstream answered %d: %s", e.Status, truncateMessage(e.Message))
	}
	return fmt.Sprintf("upstream answered %d", e.Status)
}

// upstreamStreamError is an {"error":{...}} object inside an SSE stream.
type upstreamStreamError struct{ msg string }

func (e *upstreamStreamError) Error() string { return "upstream stream error: " + e.msg }

// invalidUpstreamError is a response the proxy cannot use.
type invalidUpstreamError struct{ msg string }

func (e *invalidUpstreamError) Error() string { return e.msg }

// upstreamReadError is a failed or oversized read of an upstream body.
type upstreamReadError struct{ err error }

func (e *upstreamReadError) Error() string {
	if errors.Is(e.err, errBodyTooLarge) {
		return "the upstream answer exceeded the configured size limit"
	}
	return "reading the upstream answer failed: " + e.err.Error()
}

func (e *upstreamReadError) Unwrap() error { return e.err }

// upstreamTransportError is a connection failure or a refused dial.
type upstreamTransportError struct{ err error }

func (e *upstreamTransportError) Error() string { return "upstream request failed: " + e.err.Error() }
func (e *upstreamTransportError) Unwrap() error { return e.err }

// badRequestError is a request the proxy itself cannot build.
type badRequestError struct{ err error }

func (e *badRequestError) Error() string { return e.err.Error() }
func (e *badRequestError) Unwrap() error { return e.err }

func writeJSONBody(w http.ResponseWriter, raw []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, message, typ string, code any) {
	writeJSON(w, status, newAPIError(message, typ, code))
}
