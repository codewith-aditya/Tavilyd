package main

// Human approval for large crawls.
//
// tavily-crawl is the only MCP tool that can spend an unbounded amount of crawl
// budget from a single tool call, so it is gated. A request runs immediately
// when its effective page limit is at or below the approval limit (default 25
// pages, TAVILYD_MCP_CRAWL_APPROVAL_LIMIT) and its effective depth is at most
// autoApproveMaxDepth. Anything larger is not forwarded: the tool returns an
// approval_required document holding a signed, single-use, five-minute
// confirmation token instead. The caller (a human, or an agent relaying the
// request to one) redeems that token with tavily-crawl-confirm, which executes
// the exact approved arguments.
//
// Tokens are HMAC-SHA256 over a canonical payload binding the tool, the full
// crawl arguments, their digest, the nonce and the expiry. Anything tampered
// with fails verification; the secret never leaves the process and is never
// logged.

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// defaultApprovalLimit is the page threshold above which a crawl needs a
	// human approval, unless TAVILYD_MCP_CRAWL_APPROVAL_LIMIT overrides it.
	defaultApprovalLimit = 25
	// approvalTTL is how long an issued confirmation token stays redeemable.
	approvalTTL = 5 * time.Minute
	// autoApproveMaxDepth is the deepest crawl that runs without approval.
	autoApproveMaxDepth = 2

	// crawlDefaultLimit and crawlDefaultDepth mirror the API's own fallbacks
	// (internal/api/crawl.go): a request that omits them crawls up to 50 pages
	// at depth 1, which is already above the default approval limit.
	crawlDefaultLimit = 50
	crawlDefaultDepth = 1

	// approvalTokenPrefix versions the token format; a future format gets a new
	// prefix so old tokens fail closed instead of being misread.
	approvalTokenPrefix  = "tvly-approval"
	approvalTokenVersion = 1

	// minApprovalSecretBytes keeps an operator-supplied secret from being
	// trivially brute-forced.
	minApprovalSecretBytes = 16

	// statusApprovalRequired and statusRejected are the status values of the
	// two structured documents this file returns.
	statusApprovalRequired = "approval_required"
	statusRejected         = "rejected"

	// Audit event names.
	auditRequested = "requested"
	auditApproved  = "approved"
	auditExecuted  = "executed"
	auditRejected  = "rejected"

	// Rejection reasons. They are stable identifiers: agents branch on them and
	// audit readers aggregate on them.
	reasonInvalidToken     = "invalid_token"
	reasonInvalidSignature = "invalid_signature"
	reasonInvalidPayload   = "invalid_payload"
	reasonExpiredToken     = "expired_token"
	reasonTokenUsed        = "token_already_used"
	reasonArgsMismatch     = "args_mismatch"
)

// approvalError is a verification failure carrying a stable, client-safe
// reason. Its message never contains the token or the secret.
type approvalError struct {
	reason  string
	message string
}

func (e *approvalError) Error() string { return e.message }

func approvalFailure(reason, format string, args ...any) *approvalError {
	return &approvalError{reason: reason, message: fmt.Sprintf(format, args...)}
}

// approvalReason extracts the stable reason of a verification failure.
func approvalReason(err error) string {
	var ae *approvalError
	if errors.As(err, &ae) {
		return ae.reason
	}
	return reasonInvalidToken
}

// approvalClaims is the signed body of a confirmation token.
type approvalClaims struct {
	Version   int             `json:"v"`
	Tool      string          `json:"tool"`
	Nonce     string          `json:"nonce"`
	IssuedAt  int64           `json:"iat"`
	ExpiresAt int64           `json:"exp"`
	Limit     int             `json:"limit"`
	MaxDepth  int             `json:"max_depth"`
	ArgsHash  string          `json:"args_sha256"`
	Args      json.RawMessage `json:"args"`

	// args is the canonical argument object decoded by verify; it is not
	// serialised and never trusted from anywhere but the signed payload.
	args map[string]any
}

// expiresAt is the token deadline.
func (c *approvalClaims) expiresAt() time.Time { return time.Unix(c.ExpiresAt, 0).UTC() }

// tokenID is the non-secret identifier used in responses and the audit log.
func (c *approvalClaims) tokenID() string { return tokenIDFor(c.Nonce) }

// approvalManager mints and verifies confirmation tokens and remembers which
// nonces were redeemed so a token cannot be replayed.
type approvalManager struct {
	secret []byte
	limit  int
	ttl    time.Duration
	now    func() time.Time

	mu       sync.Mutex
	redeemed map[string]time.Time
}

func newApprovalManager(secret []byte, limit int, now func() time.Time) *approvalManager {
	if now == nil {
		now = time.Now
	}
	return &approvalManager{
		secret:   secret,
		limit:    limit,
		ttl:      approvalTTL,
		now:      now,
		redeemed: make(map[string]time.Time),
	}
}

// approvalSecret returns the token-signing secret. An operator-provided secret
// is used as-is; otherwise a random per-process secret is generated, so pending
// tokens die with the process rather than being valid against a guessable
// default. The bool reports whether the secret is ephemeral.
func approvalSecret(raw string) ([]byte, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		if len(raw) < minApprovalSecretBytes {
			return nil, false, fmt.Errorf("TAVILYD_MCP_APPROVAL_SECRET must be at least %d bytes", minApprovalSecretBytes)
		}
		return []byte(raw), false, nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, false, fmt.Errorf("generate approval secret: %w", err)
	}
	return buf, true, nil
}

// issue signs a confirmation token for exactly these arguments.
func (m *approvalManager) issue(tool string, args map[string]any, limit, depth int) (token, tokenID string, expires time.Time, err error) {
	nonce, err := randomHex(16)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("approval nonce: %w", err)
	}
	canonical, err := canonicalArgsFromMap(args)
	if err != nil {
		return "", "", time.Time{}, err
	}
	now := m.now().UTC()
	expires = now.Add(m.ttl)
	claims := approvalClaims{
		Version:   approvalTokenVersion,
		Tool:      tool,
		Nonce:     nonce,
		IssuedAt:  now.Unix(),
		ExpiresAt: expires.Unix(),
		Limit:     limit,
		MaxDepth:  depth,
		ArgsHash:  sha256Hex(canonical),
		Args:      json.RawMessage(canonical),
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", "", time.Time{}, err
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	token = approvalTokenPrefix + "." + body + "." + base64.RawURLEncoding.EncodeToString(m.mac(body))
	return token, tokenIDFor(nonce), expires, nil
}

// verify checks the signature, payload, argument digest and expiry. It returns
// the claims alongside the error for post-signature failures so the audit log
// can name the token that was rejected; tampered tokens yield nil claims because
// nothing in them is trustworthy.
func (m *approvalManager) verify(token string) (*approvalClaims, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, approvalFailure(reasonInvalidToken, "confirmation_token is required")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != approvalTokenPrefix {
		return nil, approvalFailure(reasonInvalidToken, "not a tavilyd crawl approval token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, approvalFailure(reasonInvalidToken, "token payload is not valid base64url")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, approvalFailure(reasonInvalidToken, "token signature is not valid base64url")
	}
	if !hmac.Equal(sig, m.mac(parts[1])) {
		return nil, approvalFailure(reasonInvalidSignature, "token signature does not match its payload; the token was altered or issued with a different secret")
	}
	var claims approvalClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, approvalFailure(reasonInvalidPayload, "token payload is not valid JSON")
	}
	if claims.Version != approvalTokenVersion {
		return &claims, approvalFailure(reasonInvalidPayload, "unsupported token version %d", claims.Version)
	}
	if claims.Tool != toolCrawl {
		return &claims, approvalFailure(reasonInvalidPayload, "token was issued for %q, not %q", claims.Tool, toolCrawl)
	}
	if claims.Nonce == "" || len(claims.Args) == 0 {
		return &claims, approvalFailure(reasonInvalidPayload, "token payload is missing its nonce or arguments")
	}
	canonical, err := canonicalArgs(claims.Args)
	if err != nil {
		return &claims, approvalFailure(reasonInvalidPayload, "token arguments are not a JSON object")
	}
	if !hmac.Equal([]byte(claims.ArgsHash), []byte(sha256Hex(canonical))) {
		return &claims, approvalFailure(reasonInvalidPayload, "token arguments do not match the signed digest")
	}
	var decoded map[string]any
	if err := json.Unmarshal(canonical, &decoded); err != nil {
		return &claims, approvalFailure(reasonInvalidPayload, "token arguments are not a JSON object")
	}
	claims.args = decoded
	claims.Args = json.RawMessage(canonical)
	if exp := claims.expiresAt(); !m.now().Before(exp) {
		return &claims, approvalFailure(reasonExpiredToken, "approval expired at %s; request a new approval", exp.Format(time.RFC3339))
	}
	return &claims, nil
}

// argsMap returns the approved arguments, which are the ones executed on
// confirm.
func (c *approvalClaims) argsMap() map[string]any {
	out := make(map[string]any, len(c.args))
	for k, v := range c.args {
		out[k] = v
	}
	return out
}

// redeem enforces single use: the first caller for a nonce wins. Expired
// entries are pruned so the store stays bounded by the tokens still in flight.
func (m *approvalManager) redeem(nonce string, expires time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for n, exp := range m.redeemed {
		if !now.Before(exp) {
			delete(m.redeemed, n)
		}
	}
	if _, used := m.redeemed[nonce]; used {
		return false
	}
	m.redeemed[nonce] = expires
	return true
}

// mac is HMAC-SHA256 over the prefix and the base64url payload segment.
func (m *approvalManager) mac(payload string) []byte {
	h := hmac.New(sha256.New, m.secret)
	h.Write([]byte(approvalTokenPrefix))
	h.Write([]byte("."))
	h.Write([]byte(payload))
	return h.Sum(nil)
}

// crawlPolicy is the approval decision for one tavily-crawl request.
type crawlPolicy struct {
	limit         int
	depth         int
	needsApproval bool
	reason        string
}

// evaluateCrawlPolicy resolves the effective limit and depth of a crawl and
// decides whether it needs approval. The effective values are the request's own
// or the API defaults, so an omitted limit (50 pages) is judged like an explicit
// one.
func evaluateCrawlPolicy(args map[string]any, approvalLimit int) (crawlPolicy, error) {
	p := crawlPolicy{limit: crawlDefaultLimit, depth: crawlDefaultDepth}
	limit, limitSet, err := positiveIntArg(args, "limit")
	if err != nil {
		return p, err
	}
	if limitSet {
		p.limit = limit
	}
	depth, depthSet, err := positiveIntArg(args, "max_depth")
	if err != nil {
		return p, err
	}
	if depthSet {
		p.depth = depth
	}
	limitLabel, depthLabel := "limit", "max_depth"
	if !limitSet {
		limitLabel = "default limit"
	}
	if !depthSet {
		depthLabel = "default max_depth"
	}
	var reasons []string
	if p.limit > approvalLimit {
		reasons = append(reasons, fmt.Sprintf("%s %d exceeds the %d-page approval limit", limitLabel, p.limit, approvalLimit))
	}
	if p.depth > autoApproveMaxDepth {
		reasons = append(reasons, fmt.Sprintf("%s %d exceeds the auto-approved depth %d", depthLabel, p.depth, autoApproveMaxDepth))
	}
	p.needsApproval = len(reasons) > 0
	p.reason = strings.Join(reasons, "; ")
	return p, nil
}

// positiveIntArg reads an optional positive integer argument. JSON decoding
// yields float64, but tests and internal callers may pass Go integers, so both
// are accepted.
func positiveIntArg(args map[string]any, key string) (int, bool, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, false, nil
	}
	const upperBound = 1 << 30
	var v float64
	switch n := raw.(type) {
	case float64:
		v = n
	case float32:
		v = float64(n)
	case int:
		v = float64(n)
	case int64:
		v = float64(n)
	case json.Number:
		f, err := n.Float64()
		if err != nil {
			return 0, false, fmt.Errorf("%s must be an integer", key)
		}
		v = f
	default:
		return 0, false, fmt.Errorf("%s must be an integer", key)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) {
		return 0, false, fmt.Errorf("%s must be an integer", key)
	}
	if v <= 0 || v > upperBound {
		return 0, false, fmt.Errorf("%s must be a positive integer", key)
	}
	return int(v), true, nil
}

// approvalRequiredResult is the structured tool result returned instead of
// crawling. It is JSON in a text content block, so both agents and humans can
// read it.
type approvalRequiredResult struct {
	Status            string         `json:"status"`
	Reason            string         `json:"reason"`
	Tool              string         `json:"tool"`
	Args              map[string]any `json:"args"`
	EffectiveLimit    int            `json:"effective_limit"`
	EffectiveDepth    int            `json:"effective_depth"`
	ApprovalLimit     int            `json:"approval_limit"`
	MaxDepthApproved  int            `json:"max_depth_without_approval"`
	EstimatedPages    int            `json:"estimated_pages"`
	ConfirmationToken string         `json:"confirmation_token"`
	TokenID           string         `json:"token_id"`
	ExpiresAt         string         `json:"expires_at"`
	NextStep          string         `json:"next_step"`
}

// approvalRejectedResult is the structured tool result returned when a
// confirmation token cannot be redeemed.
type approvalRejectedResult struct {
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Tool    string `json:"tool"`
	TokenID string `json:"token_id,omitempty"`
}

// auditRecord is one JSONL audit line. It never carries the approval token, the
// signing secret or API credentials.
type auditRecord struct {
	Timestamp string         `json:"timestamp"`
	Event     string         `json:"event"`
	Tool      string         `json:"tool"`
	Outcome   string         `json:"outcome"`
	Reason    string         `json:"reason,omitempty"`
	TokenID   string         `json:"token_id,omitempty"`
	ExpiresAt string         `json:"expires_at,omitempty"`
	APIStatus int            `json:"api_status,omitempty"`
	Args      map[string]any `json:"args,omitempty"`
}

// auditLogger appends one JSON object per line to TAVILYD_MCP_AUDIT_LOG. An
// empty path disables auditing. Writes are serialised and the file is reopened
// per event so external log rotation just works.
type auditLogger struct {
	path string
	mu   sync.Mutex
	now  func() time.Time
}

func newAuditLogger(path string) (*auditLogger, error) {
	path = strings.TrimSpace(path)
	a := &auditLogger{path: path, now: time.Now}
	if path == "" {
		return a, nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("TAVILYD_MCP_AUDIT_LOG: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("TAVILYD_MCP_AUDIT_LOG: %w", err)
	}
	return a, nil
}

// enabled reports whether events are written anywhere.
func (a *auditLogger) enabled() bool { return a != nil && a.path != "" }

// log writes one event. Audit failures must never break a tool call, so they are
// reported on stderr and dropped.
func (a *auditLogger) log(rec auditRecord) {
	if !a.enabled() {
		return
	}
	rec.Timestamp = a.now().UTC().Format(time.RFC3339Nano)
	line, err := json.Marshal(rec)
	if err != nil {
		log.Printf("mcp: audit event not encoded: %v", err)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	f, err := os.OpenFile(a.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("mcp: audit log open: %v", err)
		return
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(append(line, '\n')); err != nil {
		log.Printf("mcp: audit log write: %v", err)
	}
}

// sensitiveKeyFragments mark argument names whose values must not be audited.
var sensitiveKeyFragments = []string{"api_key", "apikey", "token", "secret", "password", "authorization", "credential"}

// isSensitiveKey reports whether an argument name looks like a credential.
func isSensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	for _, frag := range sensitiveKeyFragments {
		if strings.Contains(lower, frag) {
			return true
		}
	}
	return false
}

// redactArgs copies an argument map for the audit log with credential-looking
// values replaced, so an operator never leaks a key into a log file.
func redactArgs(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		if isSensitiveKey(k) {
			out[k] = "[redacted]"
			continue
		}
		out[k] = redactValue(v)
	}
	return out
}

// redactValue walks nested maps and slices, which is where a caller could hide a
// credential.
func redactValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return redactArgs(val)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = redactValue(item)
		}
		return out
	default:
		return v
	}
}

// canonicalArgs re-encodes JSON arguments into the deterministic form that is
// signed and hashed: object keys sorted, numbers kept as written.
func canonicalArgs(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("arguments are not valid JSON: %w", err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("arguments must be a JSON object")
	}
	return json.Marshal(obj)
}

// canonicalArgsFromMap canonicalises a decoded argument map.
func canonicalArgsFromMap(args map[string]any) ([]byte, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	return canonicalArgs(raw)
}

// sameArgs reports whether a caller repeated exactly the approved arguments.
func sameArgs(args map[string]any, approved json.RawMessage) bool {
	a, err := canonicalArgsFromMap(args)
	if err != nil {
		return false
	}
	b, err := canonicalArgs(approved)
	if err != nil {
		return false
	}
	return bytes.Equal(a, b)
}

// sha256Hex is the hex digest used to bind the arguments to the payload.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// randomHex returns n random bytes as hex.
func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// tokenIDFor derives the public token identifier from the nonce.
func tokenIDFor(nonce string) string {
	if len(nonce) > 16 {
		return nonce[:16]
	}
	return nonce
}

// toolResult wraps a structured document in an MCP text content block.
func toolResult(v any) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"content": []any{map[string]any{"type": "text", "text": string(b)}},
		"isError": false,
	}, nil
}

// toolResultError wraps a structured document in an MCP text content block
// marked as an error, which is how a rejected approval reaches the client.
func toolResultError(v any) (map[string]any, error) {
	res, err := toolResult(v)
	if err != nil {
		return nil, err
	}
	res["isError"] = true
	return res, nil
}
