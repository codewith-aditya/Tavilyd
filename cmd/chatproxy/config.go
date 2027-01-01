package main

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Defaults for every optional setting. They are named so the startup log, the
// tests and docs/chat-proxy.md quote exactly the same values.
const (
	defaultAddr            = ":8091"
	defaultTavilyURL       = "http://127.0.0.1:8000"
	defaultMaxRounds       = 4
	defaultTimeout         = 120 * time.Second
	defaultToolTimeout     = 60 * time.Second
	defaultBodyBytes       = 8 << 20
	defaultUpstreamBytes   = 32 << 20
	defaultToolResultBytes = 24 << 10
	maxAllowedRounds       = 32
	minBodyBytes           = 1024
	minUpstreamBytes       = 4096
	minToolResultBytes     = 512
	maxToolResultBytesC    = 1 << 20
)

// Config is the chat proxy's entire configuration. It is read once from the
// environment at startup and never mutated, so every handler can read it
// without locking.
type Config struct {
	// Addr is the listen address (CHATPROXY_ADDR), e.g. ":8091".
	Addr string
	// UpstreamBaseURL is the OpenAI-compatible base URL, without a trailing
	// slash and without /chat/completions (UPSTREAM_BASE_URL).
	UpstreamBaseURL string
	// UpstreamAPIKey is the credential sent to the upstream model server. It is
	// never logged and never returned to a client (UPSTREAM_API_KEY).
	UpstreamAPIKey string
	// UpstreamModel is the model name sent with every completion request
	// (UPSTREAM_MODEL). It is required.
	UpstreamModel string
	// TavilyURL is the base URL of the local tavilyd API (TAVILYD_URL).
	TavilyURL string
	// TavilyAPIKey is the bearer token for tavilyd (TAVILYD_API_KEY).
	TavilyAPIKey string
	// AuthKeys are the optional gateway keys a client must present
	// (CHATPROXY_AUTH_KEYS). Empty disables gateway auth.
	AuthKeys []string
	// MaxRounds is how many tool rounds may run before the proxy forces a final
	// answer (CHATPROXY_MAX_ROUNDS).
	MaxRounds int
	// Timeout bounds one client request end to end, tool rounds included
	// (CHATPROXY_TIMEOUT).
	Timeout time.Duration
	// ToolTimeout bounds one tool call against tavilyd (CHATPROXY_TOOL_TIMEOUT).
	ToolTimeout time.Duration
	// MaxBodyBytes bounds the client request body (CHATPROXY_MAX_BODY_BYTES).
	MaxBodyBytes int64
	// MaxUpstreamBytes bounds one upstream (model or tavilyd) response body
	// (CHATPROXY_MAX_UPSTREAM_BYTES).
	MaxUpstreamBytes int64
	// MaxToolResultBytes bounds the JSON handed back to the model for one tool
	// result (CHATPROXY_MAX_TOOL_RESULT_BYTES).
	MaxToolResultBytes int
}

// AuthEnabled reports whether clients must present a gateway key.
func (c Config) AuthEnabled() bool { return len(c.AuthKeys) > 0 }

// redact removes every secret this process holds from s. Everything the proxy
// logs or returns passes through it, so an upstream that echoes a credential in
// an error message cannot leak it back to the caller.
func (c Config) redact(s string) string {
	for _, secret := range []string{c.UpstreamAPIKey, c.TavilyAPIKey} {
		if secret == "" {
			continue
		}
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	return s
}

// LoadConfig reads the whole configuration from getenv (os.Getenv in main, a
// map in tests) and validates it. Every error names the variable to fix.
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		Addr:               strings.TrimSpace(firstNonEmpty(getenv("CHATPROXY_ADDR"), defaultAddr)),
		UpstreamAPIKey:     strings.TrimSpace(getenv("UPSTREAM_API_KEY")),
		UpstreamModel:      strings.TrimSpace(getenv("UPSTREAM_MODEL")),
		TavilyAPIKey:       strings.TrimSpace(getenv("TAVILYD_API_KEY")),
		AuthKeys:           parseKeyList(getenv("CHATPROXY_AUTH_KEYS")),
		MaxRounds:          defaultMaxRounds,
		Timeout:            defaultTimeout,
		ToolTimeout:        defaultToolTimeout,
		MaxBodyBytes:       defaultBodyBytes,
		MaxUpstreamBytes:   defaultUpstreamBytes,
		MaxToolResultBytes: defaultToolResultBytes,
	}
	if cfg.Addr == "" {
		return Config{}, errors.New("CHATPROXY_ADDR must not be empty (use :8091)")
	}

	upstream, err := normalizeBaseURL(getenv("UPSTREAM_BASE_URL"), true)
	if err != nil {
		return Config{}, fmt.Errorf("UPSTREAM_BASE_URL: %w", err)
	}
	cfg.UpstreamBaseURL = upstream

	if cfg.UpstreamModel == "" {
		return Config{}, errors.New("UPSTREAM_MODEL is required: the model name forwarded upstream (for example Qwen4)")
	}

	tavily, err := normalizeBaseURL(firstNonEmpty(strings.TrimSpace(getenv("TAVILYD_URL")), defaultTavilyURL), false)
	if err != nil {
		return Config{}, fmt.Errorf("TAVILYD_URL: %w", err)
	}
	cfg.TavilyURL = tavily

	if cfg.MaxRounds, err = envInt(getenv, "CHATPROXY_MAX_ROUNDS", defaultMaxRounds, 1, maxAllowedRounds); err != nil {
		return Config{}, err
	}
	if cfg.Timeout, err = envDuration(getenv, "CHATPROXY_TIMEOUT", defaultTimeout); err != nil {
		return Config{}, err
	}
	if cfg.ToolTimeout, err = envDuration(getenv, "CHATPROXY_TOOL_TIMEOUT", defaultToolTimeout); err != nil {
		return Config{}, err
	}
	// A tool call can never outlive the request that contains it.
	if cfg.ToolTimeout > cfg.Timeout {
		cfg.ToolTimeout = cfg.Timeout
	}
	if cfg.MaxBodyBytes, err = envBytes(getenv, "CHATPROXY_MAX_BODY_BYTES", defaultBodyBytes, minBodyBytes); err != nil {
		return Config{}, err
	}
	if cfg.MaxUpstreamBytes, err = envBytes(getenv, "CHATPROXY_MAX_UPSTREAM_BYTES", defaultUpstreamBytes, minUpstreamBytes); err != nil {
		return Config{}, err
	}
	maxTool, err := envInt(getenv, "CHATPROXY_MAX_TOOL_RESULT_BYTES", defaultToolResultBytes, minToolResultBytes, maxToolResultBytesC)
	if err != nil {
		return Config{}, err
	}
	cfg.MaxToolResultBytes = maxTool

	return cfg, nil
}

// normalizeBaseURL validates a base URL and strips its trailing slashes. A
// credential embedded in the URL is refused rather than ignored: it would end up
// in the startup log.
func normalizeBaseURL(raw string, upstream bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if upstream {
			return "", errors.New("is required (an OpenAI-compatible base URL ending in /v1, for example http://127.0.0.1:8000/v1)")
		}
		return "", errors.New("is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		if !strings.Contains(raw, "://") {
			return "", fmt.Errorf("%q must start with http:// or https://", raw)
		}
		return "", fmt.Errorf("%q is not a URL: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("%q must start with http:// or https://", raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf("%q has no host", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%q must not carry a query string or fragment", raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("%q must not carry credentials; use UPSTREAM_API_KEY or TAVILYD_API_KEY", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if upstream && strings.HasSuffix(u.Path, "/chat/completions") {
		return "", fmt.Errorf("%q is the completions endpoint, not the base URL; drop the /chat/completions suffix", raw)
	}
	return u.String(), nil
}

// parseKeyList splits a comma-separated list, drops blanks and duplicates and
// keeps the operator's order.
func parseKeyList(raw string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		key := strings.TrimSpace(part)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
	}
	return out
}

func envInt(getenv func(string) string, key string, def, min, max int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not an integer", key, raw)
	}
	if n < min || n > max {
		return 0, fmt.Errorf("%s: must be between %d and %d, got %d", key, min, max, n)
	}
	return n, nil
}

func envBytes(getenv func(string) string, key string, def, min int64) (int64, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a byte count", key, raw)
	}
	if n < min {
		return 0, fmt.Errorf("%s: must be at least %d bytes, got %d", key, min, n)
	}
	return n, nil
}

func envDuration(getenv func(string) string, key string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a duration (examples: 90s, 2m)", key, raw)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s: must be positive, got %q", key, raw)
	}
	return d, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
