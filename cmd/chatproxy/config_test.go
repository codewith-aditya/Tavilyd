package main

import (
	"strings"
	"testing"
	"time"
)

func envFunc(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestLoadConfigDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := LoadConfig(envFunc(map[string]string{
		"UPSTREAM_BASE_URL": "http://127.0.0.1:8000/v1/",
		"UPSTREAM_MODEL":    "Qwen4",
	}))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Addr != ":8091" {
		t.Errorf("Addr = %q, want :8091", cfg.Addr)
	}
	if cfg.UpstreamBaseURL != "http://127.0.0.1:8000/v1" {
		t.Errorf("UpstreamBaseURL = %q, want the trailing slash trimmed", cfg.UpstreamBaseURL)
	}
	if cfg.TavilyURL != defaultTavilyURL {
		t.Errorf("TavilyURL = %q, want %q", cfg.TavilyURL, defaultTavilyURL)
	}
	if cfg.MaxRounds != 4 {
		t.Errorf("MaxRounds = %d, want 4", cfg.MaxRounds)
	}
	if cfg.Timeout != 120*time.Second {
		t.Errorf("Timeout = %v, want 120s", cfg.Timeout)
	}
	if cfg.ToolTimeout != 60*time.Second {
		t.Errorf("ToolTimeout = %v, want 60s", cfg.ToolTimeout)
	}
	if cfg.MaxBodyBytes != defaultBodyBytes || cfg.MaxUpstreamBytes != defaultUpstreamBytes {
		t.Errorf("size limits = %d/%d", cfg.MaxBodyBytes, cfg.MaxUpstreamBytes)
	}
	if cfg.MaxToolResultBytes != defaultToolResultBytes {
		t.Errorf("MaxToolResultBytes = %d", cfg.MaxToolResultBytes)
	}
	if cfg.AuthEnabled() {
		t.Errorf("gateway auth is on by default")
	}
	if cfg.UpstreamAPIKey != "" || cfg.TavilyAPIKey != "" {
		t.Errorf("credentials default to empty")
	}
}

func TestLoadConfigOverrides(t *testing.T) {
	t.Parallel()
	cfg, err := LoadConfig(envFunc(map[string]string{
		"CHATPROXY_ADDR":                  "127.0.0.1:9000",
		"UPSTREAM_BASE_URL":               "https://model.example.com/openai/v1",
		"UPSTREAM_API_KEY":                "sk-upstream",
		"UPSTREAM_MODEL":                  "Qwen4",
		"TAVILYD_URL":                     "http://tavilyd:8080",
		"TAVILYD_API_KEY":                 "tvly-local",
		"CHATPROXY_AUTH_KEYS":             " key-a , key-b ,, key-a ",
		"CHATPROXY_MAX_ROUNDS":            "2",
		"CHATPROXY_TIMEOUT":               "45s",
		"CHATPROXY_TOOL_TIMEOUT":          "10s",
		"CHATPROXY_MAX_BODY_BYTES":        "65536",
		"CHATPROXY_MAX_UPSTREAM_BYTES":    "131072",
		"CHATPROXY_MAX_TOOL_RESULT_BYTES": "4096",
	}))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Addr != "127.0.0.1:9000" {
		t.Errorf("Addr = %q", cfg.Addr)
	}
	if cfg.UpstreamBaseURL != "https://model.example.com/openai/v1" {
		t.Errorf("UpstreamBaseURL = %q", cfg.UpstreamBaseURL)
	}
	if len(cfg.AuthKeys) != 2 || cfg.AuthKeys[0] != "key-a" || cfg.AuthKeys[1] != "key-b" {
		t.Errorf("AuthKeys = %v, want the two unique keys in order", cfg.AuthKeys)
	}
	if cfg.MaxRounds != 2 || cfg.Timeout != 45*time.Second || cfg.ToolTimeout != 10*time.Second {
		t.Errorf("rounds/timeouts = %d/%v/%v", cfg.MaxRounds, cfg.Timeout, cfg.ToolTimeout)
	}
	if cfg.MaxBodyBytes != 65536 || cfg.MaxUpstreamBytes != 131072 || cfg.MaxToolResultBytes != 4096 {
		t.Errorf("limits = %d/%d/%d", cfg.MaxBodyBytes, cfg.MaxUpstreamBytes, cfg.MaxToolResultBytes)
	}
}

func TestLoadConfigClampsToolTimeoutToRequestTimeout(t *testing.T) {
	t.Parallel()
	cfg, err := LoadConfig(envFunc(map[string]string{
		"UPSTREAM_BASE_URL":      "http://127.0.0.1:8000/v1",
		"UPSTREAM_MODEL":         "Qwen4",
		"CHATPROXY_TIMEOUT":      "5s",
		"CHATPROXY_TOOL_TIMEOUT": "60s",
	}))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ToolTimeout != 5*time.Second {
		t.Errorf("ToolTimeout = %v, want it clamped to the request timeout", cfg.ToolTimeout)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	t.Parallel()
	base := map[string]string{
		"UPSTREAM_BASE_URL": "http://127.0.0.1:8000/v1",
		"UPSTREAM_MODEL":    "Qwen4",
	}
	cases := []struct {
		name  string
		key   string
		value string
		want  string
	}{
		{name: "missing base url", key: "UPSTREAM_BASE_URL", value: "", want: "UPSTREAM_BASE_URL"},
		{name: "missing model", key: "UPSTREAM_MODEL", value: "", want: "UPSTREAM_MODEL"},
		{name: "completions endpoint", key: "UPSTREAM_BASE_URL", value: "http://host/v1/chat/completions", want: "completions endpoint"},
		{name: "credentials in url", key: "UPSTREAM_BASE_URL", value: "http://user:pass@host/v1", want: "must not carry credentials"},
		{name: "query string", key: "UPSTREAM_BASE_URL", value: "http://host/v1?key=1", want: "query string"},
		{name: "not a URL", key: "UPSTREAM_BASE_URL", value: "127.0.0.1:8000/v1", want: "http://"},
		{name: "bad tavily url", key: "TAVILYD_URL", value: "ftp://host", want: "TAVILYD_URL"},
		{name: "rounds too low", key: "CHATPROXY_MAX_ROUNDS", value: "0", want: "CHATPROXY_MAX_ROUNDS"},
		{name: "rounds too high", key: "CHATPROXY_MAX_ROUNDS", value: "99", want: "CHATPROXY_MAX_ROUNDS"},
		{name: "rounds not a number", key: "CHATPROXY_MAX_ROUNDS", value: "many", want: "not an integer"},
		{name: "timeout not a duration", key: "CHATPROXY_TIMEOUT", value: "two minutes", want: "not a duration"},
		{name: "timeout not positive", key: "CHATPROXY_TIMEOUT", value: "0s", want: "must be positive"},
		{name: "body limit too small", key: "CHATPROXY_MAX_BODY_BYTES", value: "10", want: "at least"},
		{name: "upstream limit too small", key: "CHATPROXY_MAX_UPSTREAM_BYTES", value: "10", want: "at least"},
		{name: "tool result limit too small", key: "CHATPROXY_MAX_TOOL_RESULT_BYTES", value: "1", want: "between"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			values := make(map[string]string, len(base)+1)
			for key, value := range base {
				values[key] = value
			}
			values[tc.key] = tc.value
			_, err := LoadConfig(envFunc(values))
			if err == nil {
				t.Fatalf("LoadConfig accepted %s=%q", tc.key, tc.value)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestConfigRedact(t *testing.T) {
	t.Parallel()
	cfg := Config{UpstreamAPIKey: "sk-secret", TavilyAPIKey: "tvly-secret"}
	got := cfg.redact("authorization: Bearer sk-secret, api_key=tvly-secret")
	if strings.Contains(got, "sk-secret") || strings.Contains(got, "tvly-secret") {
		t.Fatalf("redact left a secret in %q", got)
	}
	if got != "authorization: Bearer [redacted], api_key=[redacted]" {
		t.Errorf("redact = %q", got)
	}
	if empty := (Config{}).redact("nothing to hide"); empty != "nothing to hide" {
		t.Errorf("redact with no secrets = %q", empty)
	}
}
