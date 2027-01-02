// Command mcp exposes tavilyd as a Model Context Protocol server.
//
//	stdin/stdout JSON-RPC (stdio mode):  MCP_API_URL=http://127.0.0.1:8080 MCP_API_KEY=... mcp
//	streamable HTTP:                     mcp -http :8090
//
// Tools: tavily-search, tavily-search-images, tavily-extract, tavily-map,
// tavily-crawl, tavily-crawl-confirm, tavily-research. Requests are forwarded to
// the local HTTP API, so auth, rate limits, proxying and caching all apply
// unchanged.
//
// tavily-crawl is gated: a crawl larger than the approval limit (default 25
// pages) or deeper than depth 2 returns an approval_required document with a
// signed, single-use token instead of crawling, and tavily-crawl-confirm
// executes the exact approved request. See approval.go and docs/mcp.md.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Tool names that carry behaviour beyond proxying.
const (
	toolCrawl        = "tavily-crawl"
	toolCrawlConfirm = "tavily-crawl-confirm"
)

// Image-search bounds mirrored from POST /images. They are constants so the
// advertised schema cannot drift from the limits the API documents and enforces.
const (
	imagesMaxQueries = 10
	imagesMaxImages  = 20
)

// defaultAPIURL is the local tavilyd instance used when MCP_API_URL is unset.
const defaultAPIURL = "http://127.0.0.1:8080"

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

var tools = []toolDef{
	{Name: "tavily-search", Description: "Search the web (Tavily-compatible /search).",
		InputSchema: schema(map[string]any{
			"query":           map[string]any{"type": "string"},
			"search_depth":    map[string]any{"type": "string", "enum": []string{"basic", "advanced", "fast", "ultra-fast"}},
			"max_results":     map[string]any{"type": "integer"},
			"include_domains": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"exclude_domains": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"include_answer":  map[string]any{"type": "boolean"},
			"topic":           map[string]any{"type": "string"},
			"time_range":      map[string]any{"type": "string"},
		}, []string{"query"})},
	{Name: "tavily-search-images", Description: "Search images for 1-10 queries in one call. Answers deduplicated image URLs with thumbnail, title, source page, dimensions and file type, plus a per-query status; forward to POST /images.",
		InputSchema: schema(map[string]any{
			"queries": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"minItems":    1,
				"maxItems":    imagesMaxQueries,
				"description": "1 to 10 image search queries.",
			},
			"max_images": map[string]any{
				"type":        "integer",
				"minimum":     1,
				"maximum":     imagesMaxImages,
				"description": "Images returned per query (1-20, default 5).",
			},
			"time_range": map[string]any{
				"type":        "string",
				"enum":        []string{"day", "week", "month", "year"},
				"description": "Only images published inside this window.",
			},
			"days": map[string]any{
				"type":        "integer",
				"minimum":     1,
				"maximum":     3650,
				"description": "Recency window in days, rounded up to a time_range. Ignored when time_range is sent.",
			},
		}, []string{"queries"})},
	{Name: "tavily-extract", Description: "Extract cleaned Markdown from URLs, or one JSON object per URL shaped by json_schema (format=json).",
		InputSchema: schema(map[string]any{
			"urls":              map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"query":             map[string]any{"type": "string"},
			"chunks_per_source": map[string]any{"type": "integer"},
			"extract_depth":     map[string]any{"type": "string", "enum": []string{"basic", "advanced"}},
			"format":            map[string]any{"type": "string", "enum": []string{"markdown", "text", "json"}},
			"json_schema":       map[string]any{"type": "object", "description": `JSON Schema object (type: object, properties, required) shaping each result's "json" when format=json. Max 32 properties, 8 KB.`},
			"extract_prompt":    map[string]any{"type": "string", "description": "Optional instruction for the json path."},
			"include_images":    map[string]any{"type": "boolean"},
			"include_favicon":   map[string]any{"type": "boolean"},
		}, []string{"urls"})},
	{Name: "tavily-map", Description: "Map a site's URLs (bounded crawl).",
		InputSchema: schema(map[string]any{
			"url":          map[string]any{"type": "string"},
			"max_depth":    map[string]any{"type": "integer"},
			"max_breadth":  map[string]any{"type": "integer"},
			"limit":        map[string]any{"type": "integer"},
			"instructions": map[string]any{"type": "string"},
		}, []string{"url"})},
	{Name: toolCrawl, Description: "Crawl a site and extract cleaned content. Large crawls are held for human approval: when the page limit is above the approval limit (default 25) or max_depth is above 2, the call returns status=approval_required with a confirmation_token instead of crawling - pass that token to tavily-crawl-confirm to run the approved request.",
		InputSchema: schema(map[string]any{
			"url":           map[string]any{"type": "string"},
			"limit":         map[string]any{"type": "integer"},
			"max_depth":     map[string]any{"type": "integer"},
			"instructions":  map[string]any{"type": "string"},
			"extract_depth": map[string]any{"type": "string", "enum": []string{"basic", "advanced"}},
			"format":        map[string]any{"type": "string", "enum": []string{"markdown", "text"}},
		}, []string{"url"})},
	{Name: toolCrawlConfirm, Description: "Execute a tavily-crawl that was held for human approval. Pass the confirmation_token from the approval_required result; the approved arguments are executed exactly as requested. Tokens are single use and expire after 5 minutes.",
		InputSchema: schema(map[string]any{
			"confirmation_token": map[string]any{"type": "string", "description": "Token from the approval_required result."},
			"url":                map[string]any{"type": "string", "description": "Optional cross-check: must match the approved url."},
			"limit":              map[string]any{"type": "integer", "description": "Optional cross-check: must match the approved limit."},
			"max_depth":          map[string]any{"type": "integer", "description": "Optional cross-check: must match the approved max_depth."},
			"instructions":       map[string]any{"type": "string", "description": "Optional cross-check: must match the approved instructions."},
			"extract_depth":      map[string]any{"type": "string", "description": "Optional cross-check: must match the approved extract_depth."},
			"format":             map[string]any{"type": "string", "description": "Optional cross-check: must match the approved format."},
		}, []string{"confirmation_token"})},
	{Name: "tavily-research", Description: "Start a deep-research job and return its request_id.",
		InputSchema: schema(map[string]any{
			"input":           map[string]any{"type": "string"},
			"model":           map[string]any{"type": "string", "enum": []string{"mini", "pro", "auto"}},
			"output_length":   map[string]any{"type": "string", "enum": []string{"short", "standard", "long"}},
			"citation_format": map[string]any{"type": "string"},
		}, []string{"input"})},
}

func schema(props map[string]any, required []string) map[string]any {
	req := make([]any, len(required))
	for i, r := range required {
		req[i] = r
	}
	return map[string]any{"type": "object", "properties": props, "required": req}
}

// endpoints maps a proxied tool to its tavilyd route.
var endpoints = map[string]string{
	"tavily-search": "/search", "tavily-search-images": "/images", "tavily-extract": "/extract",
	"tavily-map": "/map", toolCrawl: "/crawl", "tavily-research": "/research",
}

// serverConfig is the process configuration. It is built from the environment by
// configFromEnv, and directly by tests.
type serverConfig struct {
	// APIURL is the tavilyd base URL (MCP_API_URL).
	APIURL string
	// APIKey is sent as a bearer token (MCP_API_KEY).
	APIKey string
	// ApprovalLimit is the page threshold above which a crawl needs approval
	// (TAVILYD_MCP_CRAWL_APPROVAL_LIMIT, default 25). Zero means every crawl
	// needs approval.
	ApprovalLimit int
	// ApprovalSecret signs confirmation tokens (TAVILYD_MCP_APPROVAL_SECRET).
	// Empty generates a random per-process secret.
	ApprovalSecret string
	// AuditLogPath is the optional JSONL audit log (TAVILYD_MCP_AUDIT_LOG).
	AuditLogPath string
	// Client overrides the HTTP client; tests point it at an httptest server.
	Client *http.Client
	// Now overrides the process clock used for token expiry; zero means
	// time.Now.
	Now func() time.Time
}

// server is the MCP adapter: it dispatches JSON-RPC, forwards tool calls to the
// API and holds the crawl approval state.
type server struct {
	apiURL string
	apiKey string
	client *http.Client

	approval          *approvalManager
	audit             *auditLogger
	ephemeralApproval bool
}

func newServer(cfg serverConfig) (*server, error) {
	if cfg.ApprovalLimit < 0 {
		return nil, fmt.Errorf("approval limit must be 0 or more, got %d", cfg.ApprovalLimit)
	}
	apiURL := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	if apiURL == "" {
		apiURL = defaultAPIURL
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	secret, ephemeral, err := approvalSecret(cfg.ApprovalSecret)
	if err != nil {
		return nil, err
	}
	audit, err := newAuditLogger(cfg.AuditLogPath)
	if err != nil {
		return nil, err
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: 300 * time.Second}
	}
	return &server{
		apiURL:            apiURL,
		apiKey:            cfg.APIKey,
		client:            client,
		approval:          newApprovalManager(secret, cfg.ApprovalLimit, now),
		audit:             audit,
		ephemeralApproval: ephemeral,
	}, nil
}

// configFromEnv reads the process configuration. Invalid values abort startup
// instead of silently falling back, matching internal/config.
func configFromEnv() (serverConfig, error) {
	cfg := serverConfig{
		APIURL:         env("MCP_API_URL", defaultAPIURL),
		APIKey:         env("MCP_API_KEY", ""),
		ApprovalLimit:  defaultApprovalLimit,
		ApprovalSecret: strings.TrimSpace(os.Getenv("TAVILYD_MCP_APPROVAL_SECRET")),
		AuditLogPath:   strings.TrimSpace(os.Getenv("TAVILYD_MCP_AUDIT_LOG")),
	}
	var errs []error
	if raw := strings.TrimSpace(os.Getenv("TAVILYD_MCP_CRAWL_APPROVAL_LIMIT")); raw != "" {
		n, err := strconv.Atoi(raw)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("TAVILYD_MCP_CRAWL_APPROVAL_LIMIT: %q is not an integer", raw))
		case n < 0:
			errs = append(errs, fmt.Errorf("TAVILYD_MCP_CRAWL_APPROVAL_LIMIT: %d is negative", n))
		default:
			cfg.ApprovalLimit = n
		}
	}
	if len(errs) > 0 {
		return cfg, errors.Join(errs...)
	}
	return cfg, nil
}

func main() {
	httpAddr := flag.String("http", "", "serve streamable HTTP on this address instead of stdio")
	flag.Parse()

	cfg, err := configFromEnv()
	if err != nil {
		log.Fatalf("mcp: %v", err)
	}
	srv, err := newServer(cfg)
	if err != nil {
		log.Fatalf("mcp: %v", err)
	}
	if srv.ephemeralApproval {
		log.Printf("mcp: TAVILYD_MCP_APPROVAL_SECRET is unset; using a random per-process approval secret, so pending approvals do not survive a restart")
	}
	if srv.audit.enabled() {
		log.Printf("mcp: appending crawl approval audit events to %s", cfg.AuditLogPath)
	}

	if *httpAddr != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/mcp", srv.handleHTTP)
		mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		log.Printf("mcp http listening on %s", *httpAddr)
		log.Fatal(http.ListenAndServe(*httpAddr, mux))
		return
	}
	if err := srv.serveStdio(os.Stdin, os.Stdout); err != nil {
		log.Fatalf("mcp: %v", err)
	}
}

// serveStdio runs the JSON-RPC loop until the input stream ends.
func (s *server) serveStdio(in io.Reader, out io.Writer) error {
	dec := json.NewDecoder(in)
	enc := json.NewEncoder(out)
	for {
		var req rpcRequest
		if err := dec.Decode(&req); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("decode: %w", err)
		}
		if req.ID == nil && strings.HasPrefix(req.Method, "notifications/") {
			continue
		}
		if err := enc.Encode(s.dispatch(req)); err != nil {
			return fmt.Errorf("encode: %w", err)
		}
	}
}

func (s *server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req rpcRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.dispatch(req))
}

func (s *server) dispatch(req rpcRequest) rpcResponse {
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "tavilyd", "version": "1.0.0"},
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": tools}
	case "tools/call":
		result, err := s.callTool(req.Params)
		if err != nil {
			resp.Result = map[string]any{"content": []any{map[string]any{"type": "text", "text": err.Error()}}, "isError": true}
		} else {
			resp.Result = result
		}
	default:
		resp.Error = &rpcError{Code: -32601, Message: "method not found: " + req.Method}
	}
	return resp
}

func (s *server) callTool(raw json.RawMessage) (map[string]any, error) {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("invalid params: %w", err)
	}
	if params.Arguments == nil {
		params.Arguments = map[string]any{}
	}
	switch params.Name {
	case toolCrawl:
		return s.callCrawl(params.Arguments)
	case toolCrawlConfirm:
		return s.callCrawlConfirm(params.Arguments)
	}
	endpoint := endpoints[params.Name]
	if endpoint == "" {
		return nil, fmt.Errorf("unknown tool %q", params.Name)
	}
	res, _, err := s.forward(endpoint, params.Arguments)
	return res, err
}

// callCrawl forwards a small crawl and holds a large one for approval.
func (s *server) callCrawl(args map[string]any) (map[string]any, error) {
	policy, err := evaluateCrawlPolicy(args, s.approval.limit)
	if err != nil {
		return nil, err
	}
	if !policy.needsApproval {
		res, _, err := s.forward(endpoints[toolCrawl], args)
		return res, err
	}
	token, tokenID, expires, err := s.approval.issue(toolCrawl, args, policy.limit, policy.depth)
	if err != nil {
		return nil, err
	}
	s.audit.log(auditRecord{
		Event:     auditRequested,
		Tool:      toolCrawl,
		Outcome:   statusApprovalRequired,
		Reason:    policy.reason,
		TokenID:   tokenID,
		ExpiresAt: expires.Format(time.RFC3339),
		Args:      redactArgs(args),
	})
	return toolResult(approvalRequiredResult{
		Status:            statusApprovalRequired,
		Reason:            policy.reason,
		Tool:              toolCrawl,
		Args:              args,
		EffectiveLimit:    policy.limit,
		EffectiveDepth:    policy.depth,
		ApprovalLimit:     s.approval.limit,
		MaxDepthApproved:  autoApproveMaxDepth,
		EstimatedPages:    policy.limit,
		ConfirmationToken: token,
		TokenID:           tokenID,
		ExpiresAt:         expires.Format(time.RFC3339),
		NextStep:          "Show the requested crawl to a human. Once approved, call " + toolCrawlConfirm + " with this confirmation_token and no other arguments to execute exactly this request.",
	})
}

// callCrawlConfirm redeems an approval token and executes the approved request.
func (s *server) callCrawlConfirm(args map[string]any) (map[string]any, error) {
	token, _ := args["confirmation_token"].(string)
	claims, err := s.approval.verify(token)
	if err != nil {
		tokenID := ""
		if claims != nil {
			tokenID = claims.tokenID()
		}
		return s.rejectApproval(tokenID, approvalReason(err), err.Error(), args)
	}
	if extra := withoutKey(args, "confirmation_token"); len(extra) > 0 && !sameArgs(extra, claims.Args) {
		return s.rejectApproval(claims.tokenID(), reasonArgsMismatch,
			"arguments differ from the approved request; call "+toolCrawlConfirm+" with only the confirmation_token to execute the approved crawl", args)
	}
	if !s.approval.redeem(claims.Nonce, claims.expiresAt()) {
		return s.rejectApproval(claims.tokenID(), reasonTokenUsed,
			"approval token was already used; request a new approval with "+toolCrawl, args)
	}
	approved := claims.argsMap()
	s.audit.log(auditRecord{
		Event:     auditApproved,
		Tool:      toolCrawlConfirm,
		Outcome:   "approved",
		TokenID:   claims.tokenID(),
		ExpiresAt: claims.expiresAt().Format(time.RFC3339),
		Args:      redactArgs(approved),
	})

	res, status, ferr := s.forward(endpoints[toolCrawl], approved)
	rec := auditRecord{
		Event:     auditExecuted,
		Tool:      toolCrawlConfirm,
		Outcome:   "ok",
		TokenID:   claims.tokenID(),
		APIStatus: status,
		Args:      redactArgs(approved),
	}
	if ferr != nil {
		rec.Outcome = "api_error"
		rec.Reason = "api_status_" + strconv.Itoa(status)
		if status == 0 {
			rec.Reason = "api_unreachable"
		}
	}
	s.audit.log(rec)
	return res, ferr
}

// rejectApproval records and reports a failed redemption.
func (s *server) rejectApproval(tokenID, reason, message string, args map[string]any) (map[string]any, error) {
	s.audit.log(auditRecord{
		Event:   auditRejected,
		Tool:    toolCrawlConfirm,
		Outcome: statusRejected,
		Reason:  reason,
		TokenID: tokenID,
		Args:    redactArgs(withoutKey(args, "confirmation_token")),
	})
	return toolResultError(approvalRejectedResult{
		Status:  statusRejected,
		Reason:  reason,
		Message: message,
		Tool:    toolCrawlConfirm,
		TokenID: tokenID,
	})
}

// withoutKey copies an argument map without one key.
func withoutKey(args map[string]any, key string) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		if k == key {
			continue
		}
		out[k] = v
	}
	return out
}

// forward posts arguments to a tavilyd endpoint and wraps the JSON response as
// an MCP content block. The API status is returned for the audit log.
func (s *server) forward(endpoint string, args map[string]any) (map[string]any, int, error) {
	body, err := json.Marshal(args)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequest(http.MethodPost, s.apiURL+endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.apiKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read api response: %w", err)
	}
	if resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("api status %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return map[string]any{
		"content": []any{map[string]any{"type": "text", "text": string(data)}},
		"isError": false,
	}, resp.StatusCode, nil
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}
