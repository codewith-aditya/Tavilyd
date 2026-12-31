package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Addr != ":8080" || cfg.RequestDeadline != 6*time.Second {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.ChunkTokens != 350 || cfg.ChunkOverlap != 50 || cfg.MaxChunksTotal != 200 {
		t.Fatalf("chunk defaults wrong: %+v", cfg)
	}
	if cfg.FetchMaxBytes != 5<<20 {
		t.Fatalf("fetch max bytes: %d", cfg.FetchMaxBytes)
	}
	if cfg.BrowserMaxTabs != 8 || cfg.FetchConcurrency != 12 {
		t.Fatalf("concurrency defaults wrong")
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{
		"HTTP_ADDR":           "0.0.0.0:9000",
		"REQUEST_DEADLINE":    "8s",
		"FETCH_MAX_BYTES":     "2M",
		"CHUNK_TOKENS":        "500",
		"CHUNK_OVERLAP":       "80",
		"API_KEY":             "one,two",
		"LOG_LEVEL":           "debug",
		"RATE_LIMIT_RPS":      "25.5",
		"BROWSER_MAX_TABS":    "4",
		"TEI_MAX_BATCH":       "16",
		"MAX_CHUNKS_PER_PAGE": "10",
		"MAX_CHUNKS_TOTAL":    "40",
		"ALLOW_PRIVATE_IPS":   "true",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.FetchMaxBytes != 2<<20 {
		t.Fatalf("bytes parse: %d", cfg.FetchMaxBytes)
	}
	if len(cfg.APIKeys) != 2 || cfg.APIKeys[1] != "two" {
		t.Fatalf("api keys: %v", cfg.APIKeys)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Fatalf("log level: %v", cfg.LogLevel)
	}
	if cfg.RateLimitRPS != 25.5 || cfg.ChunkTokens != 500 || cfg.ChunkOverlap != 80 {
		t.Fatalf("numeric overrides wrong")
	}
	if !cfg.AllowPrivateIPs {
		t.Fatal("boolean override ignored")
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	cases := map[string]map[string]string{
		"bad duration":     {"REQUEST_DEADLINE": "soon"},
		"bad int":          {"FETCH_CONCURRENCY": "x"},
		"overlap too big":  {"CHUNK_OVERLAP": "400", "CHUNK_TOKENS": "350"},
		"bad redis url":    {"REDIS_URL": "http://nope"},
		"bad searx url":    {"SEARXNG_URL": "not a url"},
		"bad log level":    {"LOG_LEVEL": "verbose"},
		"zero concurrency": {"FETCH_CONCURRENCY": "0"},
		"tabs too high":    {"BROWSER_MAX_TABS": "1000"},
		"deadline too big": {"REQUEST_DEADLINE": "120s"},
		"bad bytes":        {"FETCH_MAX_BYTES": "lots"},
		"bad link density": {"CLEAN_LINK_DENSITY": "1.5"},
		"bad min alpha":    {"CLEAN_MIN_ALPHA": "-0.1"},
		"bad token cap":    {"CLEAN_MAX_TOKEN_CHARS": "10"},
		"missing cta file": {"CLEAN_CTA_PHRASES_FILE": "/nonexistent/cta.txt"},
		"chunk totals":     {"MAX_CHUNKS_TOTAL": "5", "MAX_CHUNKS_PER_PAGE": "10"},
		// Key management: the admin credential can mint keys for every customer,
		// so a short one is a configuration error rather than a warning. 15
		// characters is the boundary immediately below the documented minimum.
		"admin key too short":   {"ADMIN_KEY": "0123456789abcde"},
		"key cache ttl too big": {"KEY_CACHE_TTL": "1h"},
		"key cache ttl zero":    {"KEY_CACHE_TTL": "0s"},
		"max api keys zero":     {"MAX_API_KEYS": "0"},
		// The limiter backend is an either/or: a typo must not silently fall back to
		// a per-process bucket under a load balancer.
		"bad rate limit backend": {"RATE_LIMIT_BACKEND": "memcached"},
		// A sub-second model budget would fail every structured extraction; an
		// hour-long one would hold the request open past the extract timeout.
		"extract llm timeout too short": {"EXTRACT_LLM_TIMEOUT": "10ms"},
		"extract llm timeout too long":  {"EXTRACT_LLM_TIMEOUT": "2m"},
		"bad extract llm flag":          {"EXTRACT_LLM": "maybe"},
	}
	for name, env := range cases {
		if _, err := LoadFrom(envMap(env)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// TestStructuredExtractionSettings pins the two knobs of /extract format=json:
// the model is on by default (the deterministic table is always available) and the
// per-call budget is bounded.
func TestStructuredExtractionSettings(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.ExtractLLM || cfg.ExtractLLMTimeout != 20*time.Second {
		t.Fatalf("defaults: llm=%v timeout=%v", cfg.ExtractLLM, cfg.ExtractLLMTimeout)
	}
	cfg, err = LoadFrom(envMap(map[string]string{"EXTRACT_LLM": "off", "EXTRACT_LLM_TIMEOUT": "5s"}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ExtractLLM || cfg.ExtractLLMTimeout != 5*time.Second {
		t.Fatalf("overrides: llm=%v timeout=%v", cfg.ExtractLLM, cfg.ExtractLLMTimeout)
	}
}

// TestKeyManagementSettings pins the four new knobs: an off-by-default
// administrative surface, a recognisable key prefix, and the two limits that keep
// the store bounded and revocation prompt.
func TestKeyManagementSettings(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AdminKey != "" {
		t.Fatalf("ADMIN_KEY default = %q, want empty (the routes must stay unmounted)", cfg.AdminKey)
	}
	if cfg.RateLimitBackend != "local" {
		// The default has to stay per-process: switching a single-replica deployment
		// onto a Redis round trip per request without being asked would be a
		// latency change disguised as a default.
		t.Fatalf("RATE_LIMIT_BACKEND default = %q, want local", cfg.RateLimitBackend)
	}
	if cfg.KeyPrefix != "tvly-" || cfg.KeyCacheTTL != 30*time.Second || cfg.MaxAPIKeys != 500 {
		t.Fatalf("key defaults = prefix %q, ttl %s, max %d; want tvly-, 30s, 500",
			cfg.KeyPrefix, cfg.KeyCacheTTL, cfg.MaxAPIKeys)
	}

	cfg, err = LoadFrom(envMap(map[string]string{
		"ADMIN_KEY":          "0123456789abcdef0123",
		"REDIS_URL":          "redis://localhost:6379",
		"RATE_LIMIT_BACKEND": "redis",
		"KEY_PREFIX":         "acme_",
		"KEY_CACHE_TTL":      "5s",
		"MAX_API_KEYS":       "25",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.RateLimitBackend != "redis" {
		t.Fatalf("RATE_LIMIT_BACKEND = %q, want redis", cfg.RateLimitBackend)
	}
	if cfg.AdminKey != "0123456789abcdef0123" {
		t.Fatalf("admin key = %q", cfg.AdminKey)
	}
	if cfg.KeyPrefix != "acme_" || cfg.KeyCacheTTL != 5*time.Second || cfg.MaxAPIKeys != 25 {
		t.Fatalf("key overrides = prefix %q, ttl %s, max %d",
			cfg.KeyPrefix, cfg.KeyCacheTTL, cfg.MaxAPIKeys)
	}
	// The store shares the Redis the rest of the service already uses, so enabling
	// the admin surface must not demand a second URL.
	if cfg.RedisURL == "" {
		t.Fatal("ADMIN_KEY blanked REDIS_URL; the key store needs the shared Redis")
	}
}

func TestLoadRejectsInvalidAddr(t *testing.T) {
	if _, err := LoadFrom(envMap(map[string]string{"HTTP_ADDR": "8080"})); err == nil {
		t.Fatal("expected invalid addr to fail")
	}
}

func TestRedactedHidesKeys(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{"API_KEY": "supersecret", "REDIS_URL": "redis://:pass@redis:6379/0"}))
	if err != nil {
		t.Fatal(err)
	}
	red := cfg.Redacted()
	keys, _ := red["api_keys"].([]string)
	if len(keys) != 1 || strings.Contains(keys[0], "supersecret") {
		t.Fatalf("api key leaked: %v", keys)
	}
	if s, _ := red["redis"].(string); strings.Contains(s, "pass") {
		t.Fatalf("redis password leaked: %s", s)
	}
}

func TestSemanticSettings(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.SemanticEnabled {
		t.Fatal("SEMANTIC_ENABLED must default to true: the semantic layer has an offline fallback")
	}
	if cfg.EmbeddingsURL != "" {
		t.Fatalf("EMBEDDINGS_URL default = %q, want empty (hash embedder)", cfg.EmbeddingsURL)
	}
	if cfg.EmbeddingsModel != "text-embedding-3-small" {
		t.Fatalf("EMBEDDINGS_MODEL default = %q", cfg.EmbeddingsModel)
	}
	if cfg.SemanticWeight != 0.35 || cfg.SemanticIndexTTL != 24*time.Hour || cfg.SemanticMaxDocs != 5000 {
		t.Fatalf("semantic defaults = weight %v, ttl %s, max %d",
			cfg.SemanticWeight, cfg.SemanticIndexTTL, cfg.SemanticMaxDocs)
	}

	cfg, err = LoadFrom(envMap(map[string]string{
		"SEMANTIC_ENABLED":   "false",
		"EMBEDDINGS_URL":     "https://embeddings.internal",
		"EMBEDDINGS_MODEL":   "bge-m3",
		"EMBEDDINGS_API_KEY": "sk-secret",
		"SEMANTIC_WEIGHT":    "0.6",
		"SEMANTIC_INDEX_TTL": "90m",
		"SEMANTIC_MAX_DOCS":  "25",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.SemanticEnabled {
		t.Fatal("SEMANTIC_ENABLED override ignored")
	}
	// on|off are the feature-toggle spellings docker-compose.minimal.yml uses;
	// true|false keep working, and a typo is still refused (see the invalid table).
	for value, want := range map[string]bool{"off": false, "on": true, "false": false, "true": true} {
		c, cerr := LoadFrom(envMap(map[string]string{"SEMANTIC_ENABLED": value}))
		if cerr != nil {
			t.Fatalf("SEMANTIC_ENABLED=%s: %v", value, cerr)
		}
		if c.SemanticEnabled != want {
			t.Fatalf("SEMANTIC_ENABLED=%s parsed as %v, want %v", value, c.SemanticEnabled, want)
		}
	}
	if cfg.EmbeddingsURL != "https://embeddings.internal" || cfg.EmbeddingsModel != "bge-m3" {
		t.Fatalf("embeddings override = %q / %q", cfg.EmbeddingsURL, cfg.EmbeddingsModel)
	}
	if cfg.SemanticWeight != 0.6 || cfg.SemanticIndexTTL != 90*time.Minute || cfg.SemanticMaxDocs != 25 {
		t.Fatalf("semantic overrides = weight %v, ttl %s, max %d",
			cfg.SemanticWeight, cfg.SemanticIndexTTL, cfg.SemanticMaxDocs)
	}
	// The key is usable but must never be printed by Redacted.
	red := cfg.Redacted()
	for k, v := range red {
		if s, ok := v.(string); ok && strings.Contains(s, "sk-secret") {
			t.Fatalf("redacted config leaked the embeddings key in %q", k)
		}
	}
	if auth, _ := red["embeddings_auth"].(bool); !auth {
		t.Fatal("redacted config should report that an embeddings key is set")
	}

	// A token smuggled into the endpoint URL must not reach the log line either.
	cfg, err = LoadFrom(envMap(map[string]string{"EMBEDDINGS_URL": "https://user:s3cr3ttoken@embeddings.internal"}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if endpoint, _ := cfg.Redacted()["embeddings"].(string); strings.Contains(endpoint, "s3cr3ttoken") {
		t.Fatalf("embeddings url credentials leaked: %s", endpoint)
	}
}

func TestSemanticSettingsRejectInvalidValues(t *testing.T) {
	cases := map[string]map[string]string{
		"weight too high":   {"SEMANTIC_WEIGHT": "1.5"},
		"negative weight":   {"SEMANTIC_WEIGHT": "-0.1"},
		"zero ttl":          {"SEMANTIC_INDEX_TTL": "0s"},
		"ttl too long":      {"SEMANTIC_INDEX_TTL": "744h"},
		"zero docs":         {"SEMANTIC_MAX_DOCS": "0"},
		"docs too high":     {"SEMANTIC_MAX_DOCS": "1000001"},
		"bad embeddings":    {"EMBEDDINGS_URL": "embeddings.internal"},
		"bad scheme":        {"EMBEDDINGS_URL": "ftp://embeddings.internal"},
		"bad semantic bool": {"SEMANTIC_ENABLED": "maybe"},
	}
	for name, env := range cases {
		if _, err := LoadFrom(envMap(env)); err == nil {
			t.Errorf("%s: expected an error for %v", name, env)
		}
	}
}

func TestBrowseSettings(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.BrowseEnabled {
		t.Fatal("BROWSE_ENABLED must default to on: the runtime is bounded by its caps")
	}
	if cfg.BrowseMaxSteps != 12 || cfg.BrowseBudget != 45*time.Second || cfg.BrowseMaxBytes != 2<<20 || cfg.BrowseMaxSessions != 2 {
		t.Fatalf("browse defaults = steps %d, budget %s, bytes %d, sessions %d",
			cfg.BrowseMaxSteps, cfg.BrowseBudget, cfg.BrowseMaxBytes, cfg.BrowseMaxSessions)
	}
	if len(cfg.BrowseAllowedHosts) != 0 {
		t.Fatalf("BROWSE_ALLOWED_HOSTS must default to empty (the seed host): %v", cfg.BrowseAllowedHosts)
	}

	cfg, err = LoadFrom(envMap(map[string]string{
		"BROWSE_ENABLED":       "off",
		"BROWSE_MAX_STEPS":     "7",
		"BROWSE_BUDGET":        "20s",
		"BROWSE_MAX_BYTES":     "3M",
		"BROWSE_ALLOWED_HOSTS": "docs.example.com, example.org",
		"BROWSE_MAX_SESSIONS":  "4",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.BrowseEnabled {
		t.Fatal("BROWSE_ENABLED=off ignored")
	}
	if cfg.BrowseMaxSteps != 7 || cfg.BrowseBudget != 20*time.Second || cfg.BrowseMaxBytes != 3<<20 || cfg.BrowseMaxSessions != 4 {
		t.Fatalf("browse overrides = %+v", cfg)
	}
	if len(cfg.BrowseAllowedHosts) != 2 || cfg.BrowseAllowedHosts[0] != "docs.example.com" {
		t.Fatalf("BROWSE_ALLOWED_HOSTS = %v", cfg.BrowseAllowedHosts)
	}

	red := cfg.Redacted()
	for _, key := range []string{"browse_enabled", "browse_max_steps", "browse_budget", "browse_max_bytes", "browse_allowed_hosts", "browse_max_sessions"} {
		if _, ok := red[key]; !ok {
			t.Fatalf("Redacted() is missing %q", key)
		}
	}
}

func TestBrowseSettingsRejectInvalidValues(t *testing.T) {
	cases := map[string]map[string]string{
		"zero steps":      {"BROWSE_MAX_STEPS": "0"},
		"steps too high":  {"BROWSE_MAX_STEPS": "51"},
		"budget too low":  {"BROWSE_BUDGET": "4s"},
		"budget too high": {"BROWSE_BUDGET": "6m"},
		"bad budget":      {"BROWSE_BUDGET": "soon"},
		// A bare number is KiB, so 0 is the only way under the 1KiB floor.
		"bytes too low":  {"BROWSE_MAX_BYTES": "0"},
		"bytes too high": {"BROWSE_MAX_BYTES": "9M"},
		"zero sessions":  {"BROWSE_MAX_SESSIONS": "0"},
		"sessions high":  {"BROWSE_MAX_SESSIONS": "33"},
		"host as url":    {"BROWSE_ALLOWED_HOSTS": "https://example.com"},
		"host with port": {"BROWSE_ALLOWED_HOSTS": "example.com:8443"},
		"host wildcard":  {"BROWSE_ALLOWED_HOSTS": "*.example.com"},
		"host with path": {"BROWSE_ALLOWED_HOSTS": "example.com/docs"},
	}
	for name, env := range cases {
		if _, err := LoadFrom(envMap(env)); err == nil {
			t.Errorf("%s: expected an error for %v", name, env)
		}
	}
}
