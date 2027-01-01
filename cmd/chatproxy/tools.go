package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// The three local tools the proxy injects into every upstream request. Their
// names are the contract with the model: a tool call with one of these names is
// executed here, everything else is handed back to the client.
const (
	toolSearch = "search"
	toolNews   = "news"
	toolCrawl  = "crawl"
)

// gatewayToolNames is the fixed tool order, search first because a model that
// has to pick one should pick it.
var gatewayToolNames = []string{toolSearch, toolNews, toolCrawl}

// gatewayToolSchemas holds the JSON injected upstream. The parameter set is
// deliberately small: query/max_results for the two search tools and url for
// crawl. Every extra knob is a chance for the model to get it wrong, and the
// tavilyd defaults are already sensible.
var gatewayToolSchemas = map[string]json.RawMessage{
	toolSearch: json.RawMessage(`{
  "type": "function",
  "function": {
    "name": "search",
    "description": "Search the web. Returns ranked results with a title, url, content snippet and score. Use it for current facts, documentation, comparisons and any question that needs sources.",
    "parameters": {
      "type": "object",
      "properties": {
        "query": {"type": "string", "description": "The search query, in natural language."},
        "max_results": {"type": "integer", "description": "How many results to return. Default 5, maximum 20.", "minimum": 1, "maximum": 20}
      },
      "required": ["query"],
      "additionalProperties": false
    }
  }
}`),
	toolNews: json.RawMessage(`{
  "type": "function",
  "function": {
    "name": "news",
    "description": "Search recent news articles only. Returns ranked articles with a title, url, content snippet and publication date when known. Prefer it over search for questions about recent events.",
    "parameters": {
      "type": "object",
      "properties": {
        "query": {"type": "string", "description": "The news query, in natural language."},
        "max_results": {"type": "integer", "description": "How many articles to return. Default 5, maximum 20.", "minimum": 1, "maximum": 20}
      },
      "required": ["query"],
      "additionalProperties": false
    }
  }
}`),
	toolCrawl: json.RawMessage(`{
  "type": "function",
  "function": {
    "name": "crawl",
    "description": "Fetch one URL and return its text as clean markdown. Use it when a search result must be read in full. Long pages are truncated.",
    "parameters": {
      "type": "object",
      "properties": {
        "url": {"type": "string", "description": "Absolute http(s) URL of the page to read."}
      },
      "required": ["url"],
      "additionalProperties": false
    }
  }
}`),
}

// toolPlan is the tool payload for one upstream request plus the set of names
// the gateway owns and therefore executes itself.
type toolPlan struct {
	tools   []json.RawMessage
	gateway map[string]bool
}

// planTools appends the gateway tools to the client's tools. A client tool that
// already uses one of the gateway names wins: duplicate function names are a
// protocol error upstream, and the caller's own tool is never hijacked.
func planTools(clientTools []json.RawMessage) toolPlan {
	plan := toolPlan{
		tools:   make([]json.RawMessage, 0, len(clientTools)+len(gatewayToolNames)),
		gateway: make(map[string]bool, len(gatewayToolNames)),
	}
	declared := make(map[string]bool, len(clientTools))
	for _, raw := range clientTools {
		plan.tools = append(plan.tools, raw)
		if name := toolName(raw); name != "" {
			declared[name] = true
		}
	}
	for _, name := range gatewayToolNames {
		if declared[name] {
			continue
		}
		plan.tools = append(plan.tools, gatewayToolSchemas[name])
		plan.gateway[name] = true
	}
	return plan
}

// toolName reads function.name out of a tool definition, tolerating a malformed
// entry (an upstream will reject it; the proxy does not need to).
func toolName(raw json.RawMessage) string {
	var def struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &def); err != nil {
		return ""
	}
	return strings.TrimSpace(def.Function.Name)
}

// splitToolCalls separates the calls the gateway executes from the ones the
// client has to execute itself.
func splitToolCalls(calls []toolCall, plan toolPlan) (gateway, client []toolCall) {
	for _, call := range calls {
		if plan.gateway[call.Function.Name] {
			gateway = append(gateway, call)
			continue
		}
		client = append(client, call)
	}
	return gateway, client
}

// normalizeToolCalls gives every call an id and the "function" type: the tool
// result must echo the id, and a stream may omit both.
func normalizeToolCalls(calls []toolCall) {
	for i := range calls {
		if strings.TrimSpace(calls[i].ID) == "" {
			calls[i].ID = newToolCallID()
		}
		if strings.TrimSpace(calls[i].Type) == "" {
			calls[i].Type = "function"
		}
	}
}

// toolResult is one executed call, ready to become a role:"tool" message.
type toolResult struct {
	CallID  string
	Name    string
	Content string
	Failed  bool
}

// toolRunner executes gateway tool calls against the local tavilyd API. It
// holds no per-request state: the client's session id travels with every call.
type toolRunner struct {
	cfg    Config
	client *http.Client
	log    *slog.Logger
}

// run executes one tool call and never returns an error to the caller: a
// failing tool becomes a tool result describing the failure, so the model can
// recover (retry, search instead of crawl) instead of the client seeing a 502.
func (t *toolRunner) run(ctx context.Context, call toolCall, session string) toolResult {
	started := time.Now()
	res := toolResult{CallID: call.ID, Name: call.Function.Name}

	cctx, cancel := context.WithTimeout(ctx, t.cfg.ToolTimeout)
	defer cancel()

	var (
		payload string
		err     error
	)
	switch call.Function.Name {
	case toolSearch:
		payload, err = t.searchTool(cctx, call.Function.argsOrObject(), session)
	case toolNews:
		payload, err = t.newsTool(cctx, call.Function.argsOrObject(), session)
	case toolCrawl:
		payload, err = t.crawlTool(cctx, call.Function.argsOrObject(), session)
	default:
		// splitToolCalls only routes gateway names here, so this is a bug, not
		// a client error; the model still gets an answer it can act on.
		err = &toolArgsError{msg: "this gateway does not implement the tool " + call.Function.Name}
	}
	if err != nil {
		res.Failed = true
		payload = errorPayload(t.describeToolError(err))
	}
	res.Content = payload

	log := t.log
	if log != nil {
		log.Info("tool.call",
			"tool", res.Name,
			"session_id", session,
			"ok", !res.Failed,
			"bytes", len(res.Content),
			"duration_ms", time.Since(started).Milliseconds(),
		)
	}
	return res
}

// describeToolError turns a transport failure into text the model can use,
// without ever quoting a credential.
func (t *toolRunner) describeToolError(err error) string {
	var argsErr *toolArgsError
	if errors.As(err, &argsErr) {
		return argsErr.Error()
	}
	var status *tavilyStatusError
	if errors.As(err, &status) {
		if status.Message != "" {
			return fmt.Sprintf("the search API answered HTTP %d: %s", status.Status, truncateMessage(status.Message))
		}
		return fmt.Sprintf("the search API answered HTTP %d", status.Status)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "the search API did not answer before the tool timeout"
	}
	return truncateMessage(t.cfg.redact("the search API request failed: " + err.Error()))
}

// searchTool runs POST /search.
func (t *toolRunner) searchTool(ctx context.Context, rawArgs, session string) (string, error) {
	args, err := parseSearchArgs(rawArgs)
	if err != nil {
		return "", err
	}
	res, err := t.search(ctx, "/search", args, "", session)
	if err != nil {
		return "", err
	}
	return t.encodeSearch(res), nil
}

// newsTool runs POST /news. Until a deployment ships that route, a 404/405/501
// falls back to POST /search with topic=news, so the model gets news either way
// and the tool result says which path answered.
func (t *toolRunner) newsTool(ctx context.Context, rawArgs, session string) (string, error) {
	args, err := parseSearchArgs(rawArgs)
	if err != nil {
		return "", err
	}
	res, err := t.search(ctx, "/news", args, "", session)
	if err != nil {
		var status *tavilyStatusError
		if errors.As(err, &status) && (status.Status == http.StatusNotFound || status.Status == http.StatusMethodNotAllowed || status.Status == http.StatusNotImplemented) {
			fallback, fallbackErr := t.search(ctx, "/search", args, "news", session)
			if fallbackErr != nil {
				return "", fallbackErr
			}
			fallback.Note = "the news endpoint is not available on this deployment; these results come from search with topic=news"
			return t.encodeSearch(fallback), nil
		}
		return "", err
	}
	return t.encodeSearch(res), nil
}

// crawlTool runs POST /crawl for one URL.
func (t *toolRunner) crawlTool(ctx context.Context, rawArgs, session string) (string, error) {
	var args struct {
		URL string `json:"url"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return "", &toolArgsError{msg: "arguments are not valid JSON: " + err.Error()}
	}
	args.URL = strings.TrimSpace(args.URL)
	if args.URL == "" {
		return "", &toolArgsError{msg: "url is required"}
	}

	payload := map[string]any{"url": args.URL}
	if session != "" {
		payload["session_id"] = session
	}
	var out tavilyCrawlResponse
	if err := t.call(ctx, "/crawl", payload, session, &out); err != nil {
		return "", err
	}

	res := crawlToolResult{URL: args.URL}
	parts := make([]string, 0, len(out.Results))
	for _, page := range out.Results {
		text := strings.TrimSpace(page.RawContent)
		if text == "" {
			continue
		}
		parts = append(parts, text)
	}
	res.Content = strings.Join(parts, "\n\n---\n\n")
	if res.Content == "" {
		res.Note = "the crawl returned no page text for this URL"
	}
	return t.encodeCrawl(res), nil
}

// searchArgs is the parameter object of the search and news tools.
type searchArgs struct {
	Query      string `json:"query"`
	MaxResults *int   `json:"max_results"`
}

func parseSearchArgs(raw string) (searchArgs, error) {
	var args searchArgs
	if err := decodeArgs(raw, &args); err != nil {
		return searchArgs{}, &toolArgsError{msg: "arguments are not valid JSON: " + err.Error()}
	}
	args.Query = strings.TrimSpace(args.Query)
	if args.Query == "" {
		return searchArgs{}, &toolArgsError{msg: "query is required"}
	}
	// tavilyd rejects a query over 400 characters and a count outside 1-20;
	// clamp here so a sloppy tool call still produces an answer.
	if runes := []rune(args.Query); len(runes) > 400 {
		args.Query = string(runes[:400])
	}
	max := defaultToolResults
	if args.MaxResults != nil {
		max = *args.MaxResults
	}
	switch {
	case max < 1:
		max = 1
	case max > 20:
		max = 20
	}
	args.MaxResults = &max
	return args, nil
}

// defaultToolResults is how many results a tool call returns when the model
// does not say. Five keeps the context small and is enough to answer.
const defaultToolResults = 5

// search calls one search-shaped endpoint and shapes the response for the model.
func (t *toolRunner) search(ctx context.Context, path string, args searchArgs, topic, session string) (searchToolResult, error) {
	payload := map[string]any{
		"query":       args.Query,
		"max_results": *args.MaxResults,
	}
	if topic != "" {
		payload["topic"] = topic
	}
	if session != "" {
		payload["session_id"] = session
	}

	var out tavilySearchResponse
	if err := t.call(ctx, path, payload, session, &out); err != nil {
		return searchToolResult{}, err
	}

	hits := out.Results
	if len(hits) == 0 {
		hits = out.Articles
	}
	res := searchToolResult{
		Query:      args.Query,
		MaxResults: *args.MaxResults,
		Total:      len(hits),
	}
	for _, hit := range hits {
		if hit.URL == "" && hit.Title == "" && hit.Content == "" {
			continue
		}
		entry := searchHit{
			Title:   strings.TrimSpace(hit.Title),
			URL:     strings.TrimSpace(hit.URL),
			Content: strings.TrimSpace(hit.Content),
			Score:   hit.Score,
		}
		if hit.PublishedDate != nil {
			entry.PublishedDate = strings.TrimSpace(*hit.PublishedDate)
		}
		res.Results = append(res.Results, entry)
	}
	res.Count = len(res.Results)
	if out.Answer != nil {
		res.Answer = strings.TrimSpace(*out.Answer)
	}
	return res, nil
}

// encodeSearch serialises a tool result and shrinks it until it fits the
// configured budget: whole trailing results are dropped first, then the last
// snippet is shortened. The model always receives valid JSON.
func (t *toolRunner) encodeSearch(res searchToolResult) string {
	budget := t.cfg.MaxToolResultBytes
	for i := 0; i < 64; i++ {
		encoded, err := json.Marshal(res)
		if err != nil {
			return errorPayload("the search result could not be encoded")
		}
		if len(encoded) <= budget {
			return string(encoded)
		}
		if n := len(res.Results); n > 1 {
			res.Results = res.Results[:n-1]
			res.Count = len(res.Results)
			res.Truncated = true
			continue
		}
		if len(res.Results) == 1 {
			hit := &res.Results[0]
			over := len(encoded) - budget
			if keep := len(hit.Content) - over - 32; keep > 0 {
				hit.Content = clipText(hit.Content, keep)
				res.Truncated = true
				continue
			}
			res.Results = nil
			res.Count = 0
			res.Truncated = true
			continue
		}
		// No results left to drop: shed the optional text and stop.
		if res.Answer == "" && res.Note == "" {
			break
		}
		res.Answer = ""
		res.Note = ""
	}
	return errorPayload("the search result was too large to return")
}

// encodeCrawl serialises a crawl result, shortening the page text to fit.
func (t *toolRunner) encodeCrawl(res crawlToolResult) string {
	budget := t.cfg.MaxToolResultBytes
	for i := 0; i < 16; i++ {
		encoded, err := json.Marshal(res)
		if err != nil {
			return errorPayload("the crawled page could not be encoded")
		}
		if len(encoded) <= budget {
			return string(encoded)
		}
		over := len(encoded) - budget
		keep := len(res.Content) - over - 32
		if keep <= 0 {
			res.Content = ""
			res.Truncated = true
			break
		}
		res.Content = clipText(res.Content, keep)
		res.Truncated = true
	}
	encoded, err := json.Marshal(res)
	if err != nil || len(encoded) > budget {
		return errorPayload("the crawled page was too large to return")
	}
	return string(encoded)
}

// call POSTs JSON to the local tavilyd API and decodes the answer. Both the
// response size and the time are bounded: a runaway crawl must not become the
// gateway's memory or its whole request budget.
func (t *toolRunner) call(ctx context.Context, path string, payload any, session string, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode %s request: %w", path, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.cfg.TavilyURL+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build %s request: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if session != "" {
		req.Header.Set("X-Session-Id", session)
	}
	if t.cfg.TavilyAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.cfg.TavilyAPIKey)
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return &toolTransportError{path: path, err: err}
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := readLimited(resp.Body, t.cfg.MaxUpstreamBytes)
	if err != nil {
		return &toolTransportError{path: path, err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return &tavilyStatusError{Path: path, Status: resp.StatusCode, Message: apiErrorMessage(raw)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode %s response: %w", path, err)
	}
	return nil
}

// tavilySearchResponse is the shape shared by /search and the future /news
// route. Results are accepted under either key so a news endpoint that answers
// with "articles" still works.
type tavilySearchResponse struct {
	Query     string      `json:"query"`
	Answer    *string     `json:"answer"`
	Results   []tavilyHit `json:"results"`
	Articles  []tavilyHit `json:"articles"`
	RequestID string      `json:"request_id"`
}

type tavilyHit struct {
	Title         string  `json:"title"`
	URL           string  `json:"url"`
	Content       string  `json:"content"`
	Score         float64 `json:"score"`
	PublishedDate *string `json:"published_date"`
}

type tavilyCrawlResponse struct {
	BaseURL string `json:"base_url"`
	Results []struct {
		URL        string `json:"url"`
		RawContent string `json:"raw_content"`
	} `json:"results"`
	RequestID string `json:"request_id"`
}

// searchToolResult is the JSON the model receives for search and news.
type searchToolResult struct {
	Query      string      `json:"query"`
	MaxResults int         `json:"max_results"`
	Count      int         `json:"count"`
	Total      int         `json:"total"`
	Results    []searchHit `json:"results"`
	Answer     string      `json:"answer,omitempty"`
	Note       string      `json:"note,omitempty"`
	Truncated  bool        `json:"truncated,omitempty"`
}

type searchHit struct {
	Title         string  `json:"title"`
	URL           string  `json:"url"`
	Content       string  `json:"content"`
	Score         float64 `json:"score"`
	PublishedDate string  `json:"published_date,omitempty"`
}

// crawlToolResult is the JSON the model receives for crawl.
type crawlToolResult struct {
	URL       string `json:"url"`
	Content   string `json:"content"`
	Note      string `json:"note,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// tavilyStatusError is a non-200 answer from the local API.
type tavilyStatusError struct {
	Path    string
	Status  int
	Message string
}

func (e *tavilyStatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s answered %d: %s", e.Path, e.Status, truncateMessage(e.Message))
	}
	return fmt.Sprintf("%s answered %d", e.Path, e.Status)
}

// toolTransportError is a connection failure, a timeout or an oversized body.
type toolTransportError struct {
	path string
	err  error
}

func (e *toolTransportError) Error() string {
	return fmt.Sprintf("%s request failed: %v", e.path, e.err)
}
func (e *toolTransportError) Unwrap() error { return e.err }

// toolArgsError is a tool call the model got wrong; the text goes straight back
// to it as the tool result.
type toolArgsError struct{ msg string }

func (e *toolArgsError) Error() string { return e.msg }

func decodeArgs(raw string, out any) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	return dec.Decode(out)
}

func errorPayload(message string) string {
	encoded, err := json.Marshal(struct {
		Error string `json:"error"`
	}{Error: message})
	if err != nil {
		return `{"error":"the tool call failed"}`
	}
	return string(encoded)
}

// errBodyTooLarge reports an upstream body over the configured cap. It is a
// sentinel so callers can tell it apart from a network failure.
var errBodyTooLarge = errors.New("response body exceeded the configured limit")

// readLimited reads at most limit bytes and fails when the body is longer,
// instead of silently returning a truncated JSON document.
func readLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errBodyTooLarge
	}
	return b, nil
}

// apiErrorMessage pulls the human-readable message out of a tavilyd error body
// ({"detail":{"error":"..."}}) or an OpenAI error body ({"error":{...}}),
// falling back to the first few hundred bytes of the body.
func apiErrorMessage(raw []byte) string {
	var envelope struct {
		Detail struct {
			Error string `json:"error"`
		} `json:"detail"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil {
		if msg := strings.TrimSpace(envelope.Detail.Error); msg != "" {
			return msg
		}
		if len(envelope.Error) > 0 && !isJSONNull(envelope.Error) {
			var text string
			if err := json.Unmarshal(envelope.Error, &text); err == nil && strings.TrimSpace(text) != "" {
				return strings.TrimSpace(text)
			}
			var obj upstreamError
			if err := json.Unmarshal(envelope.Error, &obj); err == nil && obj.text() != "" {
				return obj.text()
			}
		}
	}
	return truncateMessage(string(raw))
}
