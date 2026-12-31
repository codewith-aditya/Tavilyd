// Package config parses and validates every tunable from the environment into
// one typed struct. Loading fails fast: an invalid value aborts startup with an
// aggregated error instead of silently falling back to a default.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config is the single source of truth for runtime tunables.
type Config struct {
	// HTTP server
	Addr              string
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	ShutdownTimeout   time.Duration
	MaxBodyBytes      int64
	RequestDeadline   time.Duration

	// Auth
	APIKeys []string
	// AdminKey guards the key-management endpoints (POST/GET/DELETE /keys).
	// Empty means the endpoints are not mounted at all: key administration is
	// opt-in, and a service with no administrative surface is easier to defend
	// than one with a locked door on it.
	AdminKey string
	// KeyCacheTTL is how long a loaded key snapshot is trusted before Redis is
	// read again. It is also the worst-case delay before a revoked key stops
	// working on a second replica.
	KeyCacheTTL time.Duration
	// KeyPrefix starts every generated key so it is recognisable in a log.
	KeyPrefix string
	// MaxAPIKeys caps stored records, revoked ones included.
	MaxAPIKeys int

	// Content cleanup
	CleanEnabled            bool
	CleanMaxTokenChars      int
	CleanLinkDensity        float64
	CleanMinAlpha           float64
	CleanCTAPhrasesFile     string
	CleanCTAPhrases         []string
	MinResultScore          float64
	MinRelativeScore        float64
	SnippetMinRelativeScore float64
	SnippetFallback         bool
	SnippetMaxChars         int
	SnippetAdvancedChars    int
	RawContentMaxChars      int
	CacheVersion            string

	// Cache
	RedisURL         string
	RedisTimeout     time.Duration
	CacheTTL         time.Duration
	ExtractCacheTTL  time.Duration
	NegativeCacheTTL time.Duration
	LRUEntries       int

	// Discovery
	SearxURL              string
	SearxProxyURL         string
	SearchEngines         []string
	SearchEnginesPerQuery int
	SearchEngineCooldown  time.Duration
	SearxTimeout          time.Duration
	SearxCandidatePad     int
	SearxMaxConns         int
	SearxBreaker          BreakerConfig

	// Extraction
	FetchBasicTimeout    time.Duration
	FetchAdvancedTimeout time.Duration
	FetchTotalTimeout    time.Duration
	FetchMaxBytes        int64
	FetchConcurrency     int
	FetchUserAgent       string
	BrowserURL           string
	BrowserMaxTabs       int
	BrowserIdleTimeout   time.Duration
	BrowserBreaker       BreakerConfig
	// PDF extraction. A PDF fetched by /extract or /crawl is parsed rather than
	// run through readability. PDFMaxPages caps the work per document (0 reads
	// every page up to the parser's own ceiling) and PDFMaxBytes caps the
	// download; the fetch tier's FETCH_MAX_BYTES still applies first, so a PDF
	// larger than that is rejected before it reaches the parser.
	PDFEnabled  bool
	PDFMaxPages int
	PDFMaxBytes int64

	// Browsing runtime (the bounded session a research agent drives). It is
	// deliberately separate from the BROWSER_* extraction tier above: one is a
	// one-shot render of a URL, the other is a stateful tab with a step budget.
	BrowseEnabled bool
	// BrowseMaxSteps caps agent actions (open, click, read, screenshot) in one
	// session, not page loads: a click that navigates is one step.
	BrowseMaxSteps int
	// BrowseBudget is the wall-clock ceiling of one session, from first open.
	BrowseBudget time.Duration
	// BrowseMaxBytes caps the text of one observation (and one screenshot).
	BrowseMaxBytes int64
	// BrowseAllowedHosts restricts where a session may navigate. Empty means
	// "the seed URL's host", which is the useful default for a research agent.
	BrowseAllowedHosts []string
	// BrowseMaxSessions caps concurrent browsing sessions per process. Each one
	// is a Chromium tab, so this is a memory and abuse ceiling, not a queue size.
	BrowseMaxSessions int

	// Screenshots (POST /screenshot). They reuse BROWSER_URL but keep their own
	// budget: a full-page render legitimately takes seconds, while the extraction
	// tier's timeout is sized for a DOM dump.
	ScreenshotEnabled bool
	// ScreenshotTTL is how long a rendered PNG is served from the cache. 0
	// disables caching, so every request pays for a fresh render.
	ScreenshotTTL time.Duration
	// ScreenshotTimeout is the hard ceiling of one capture, navigation included.
	ScreenshotTimeout time.Duration
	// ScreenshotMaxBytes drops a capture larger than this instead of truncating
	// it: half a PNG is not an image.
	ScreenshotMaxBytes int64

	// Reranking
	//
	// RerankProvider selects the ranking backend. "tei" (the default) uses the
	// cross-encoder at TEIURL and degrades to BM25 when it is unreachable; "none"
	// is the BM25-only profile: no TEI client is built at all, so a deployment
	// without the reranker sidecar (docker-compose.minimal.yml) never pays for a
	// dial to a host that does not exist before falling back.
	RerankProvider string
	TEIURL         string
	TEITimeout     time.Duration
	TEIMaxBatch    int
	TEIParallelism int
	TEIModel       string
	// IdempotencyTTL is how long a completed POST response is kept for replay
	// when the caller sends an Idempotency-Key. 0 disables the feature.
	IdempotencyTTL time.Duration

	ChunkTokens       int
	ChunkOverlap      int
	MaxChunksPerPage  int
	MaxChunksTotal    int
	CharsPerToken     float64
	TokenSafetyMargin float64
	TEIBreaker        BreakerConfig

	// Proxy layer
	ProxyMode             string
	ProxyEndpoint         string
	ProxyStickyTemplate   string
	ProxyListFile         string
	ProxyPolicy           string
	ProxyHostRulesFile    string
	ProxyConnectTimeout   time.Duration
	ProxyFetchExtra       time.Duration
	ProxyMaxRetries       int
	ProxyMaxConnsPerProxy int
	ProxyHostMemoryTTL    time.Duration
	ProxySearXNG          bool
	ProxyTLSInsecure      bool
	// PIIBlock refuses a query that carries an identifier (email, phone, card,
	// SSN, IBAN) before it leaves the box. Off is an explicit opt-out, not a
	// default: an unconfigured deployment must not ship PII to search engines.
	PIIBlock bool
	// InjectionScan labels fetched content that tries to steer the model, and
	// InjectionBlock drops it instead of labelling it.
	InjectionScan  bool
	InjectionBlock bool
	// SnapshotTTL is how long a captured search payload stays available for
	// snapshot_id replay.
	SnapshotTTL time.Duration

	// Limits / security
	RateLimitRPS   float64
	RateLimitBurst int
	// KeyCrawlConcurrency caps how many /crawl and /map requests one caller may
	// have running at the same time. Those two endpoints fan out into hundreds of
	// fetches, so a rate limit alone lets one caller consume the whole fetch pool.
	// 0 disables the cap. The counter is per process, so N replicas allow N times
	// this number until the limiter moves into Redis.
	KeyCrawlConcurrency int
	// PostgresURL is the system of record for managed API keys when
	// KEY_STORE=postgres. Redis stays the cache, the queue and the counters; identity
	// is the one thing that must survive a FLUSHALL.
	PostgresURL string
	// KeyStoreBackend chooses where key records live: "redis" (cache, default) or
	// "postgres" (durable). The interface above them is identical.
	KeyStoreBackend string
	// ReplicaID names this process in the shared research queue. It has to be stable
	// across restarts: a replica that comes back under a new id finds its own backlog
	// orphaned and waits for a sibling to adopt it. Empty means "derive it from the
	// hostname and listen address".
	ReplicaID string
	// RateLimitBackend chooses where the token bucket lives. "local" keeps one
	// bucket per process, which is exact and free on a single replica. "redis"
	// shares one bucket across replicas, because two processes each allowing the
	// configured rps means the customer gets twice the limit.
	RateLimitBackend string
	CreditLimit      int
	// CreditLimitPeriod selects which bucket the quota is measured over:
	// "all" (lifetime, default) or "month" (calendar month, UTC). The monthly
	// bucket resets by construction, so no cron job is involved.
	CreditLimitPeriod string
	// CreditLimitMonthly is the cap used when CreditLimitPeriod == "month".
	// 0 disables the quota in that mode.
	CreditLimitMonthly int
	AllowPrivateIPs    bool
	SSRFAllowlist      []string
	MaxRedirects       int

	// LLM backend (research)
	LLMBaseURL         string
	LLMAPIKey          string
	LLMModel           string
	LLMContextTokens   int
	LLMMaxOutputTokens int
	LLMTimeout         time.Duration
	LLMConnectTimeout  time.Duration
	LLMHealthTimeout   time.Duration
	LLMAnswerTimeout   time.Duration
	LLMMaxConcurrency  int
	LLMThinking        string
	LLMCAFile          string
	// ExtractLLM lets the model shape /extract format=json responses. Off (or no
	// LLM_BASE_URL/LLM_API_KEY) means the deterministic field table runs, which is
	// a complete answer that needs no external service.
	ExtractLLM bool
	// ExtractLLMTimeout bounds one model call for structured extraction. The
	// request timeout still applies on top, so this is a per-URL ceiling.
	ExtractLLMTimeout time.Duration

	// Research
	ResearchEnabled       bool
	ResearchWorkers       int
	ResearchQueue         int
	ResearchResultTTL     time.Duration
	ResearchMaxJobsPerKey int
	ResearchDeadlineMini  time.Duration
	ResearchDeadlinePro   time.Duration
	// ResearchSynthesisTimeout bounds the final report/JSON call. It is a
	// separate grace window: the research loop deadline may already be spent,
	// and a slow local model still needs time to write its findings down.
	ResearchSynthesisTimeout time.Duration
	ResearchMaxLLMCallsMini  int
	ResearchMaxLLMCallsPro   int
	ResearchMaxPagesMini     int
	ResearchMaxPagesPro      int
	ResearchMaxTokensMini    int
	ResearchMaxTokensPro     int
	ResearchCreateStatus     int
	// ResearchJobTTL bounds the manager's in-memory job map: a job is evicted
	// this long after it reached a terminal status. It is unrelated to
	// ResearchResultTTL, which expires the Redis copy that GET falls back to.
	// 0 disables time-based eviction.
	ResearchJobTTL time.Duration
	// ResearchMaxJobs caps that same map, dropping the oldest finished jobs
	// first. 0 disables the cap.
	ResearchMaxJobs int

	// Semantic layer for the Exa facade. Embeddings are used here and nowhere
	// else: /search keeps its cross-encoder ranking unchanged, because a second
	// ranking signal on the Tavily surface would silently move existing results.
	SemanticEnabled bool
	// EmbeddingsURL selects the OpenAI-compatible embeddings endpoint. Empty
	// means the built-in hash embedder: deterministic, offline, and lexical
	// rather than semantic.
	EmbeddingsURL    string
	EmbeddingsModel  string
	EmbeddingsAPIKey string
	// SemanticWeight is the share of the blended score that comes from cosine
	// similarity. 0 keeps the lexical order, 1 ranks on embeddings alone.
	SemanticWeight float64
	// SemanticIndexTTL is how long a fetched page stays searchable through
	// /exa/findSimilar, and how long its URL is remembered as already embedded.
	SemanticIndexTTL time.Duration
	// SemanticMaxDocs bounds the per-replica index.
	SemanticMaxDocs int
	// VectorStore selects the index backend: "memory" keeps it in this process,
	// "file" writes it to VectorPath so a restart does not empty it. Neither
	// needs a service; a shared backend (pgvector) is the Store interface's job,
	// not a third value here.
	VectorStore string
	// VectorPath is the gob file VECTOR_STORE=file reads and writes. Required in
	// that mode: a file store with no path would silently be a memory store.
	VectorPath string

	// Local mini-index: a gob-backed BM25 index of pages the operator seeded
	// with POST /index. Off by default - it is an opt-in corpus, not a web
	// index - and INDEX_PATH is required when it is on. See docs/index.md.
	IndexEnabled bool
	// IndexPath is the gob file that holds the corpus. It is created on the
	// first seed and replaced atomically on every save.
	IndexPath string
	// IndexMaxPages caps stored documents; the oldest fetched page is evicted
	// first, so the cap is also the memory ceiling.
	IndexMaxPages int

	// Observability
	LogLevel     slog.Level
	MetricsAddr  string
	PprofAddr    string
	OTelEnabled  bool
	OTelEndpoint string
	OTelInsecure bool
	ServiceName  string
}

// BreakerConfig configures a per-dependency circuit breaker.
type BreakerConfig struct {
	MaxRequests uint32
	Interval    time.Duration
	Timeout     time.Duration
}

// Load reads configuration from the process environment.
func Load() (*Config, error) { return LoadFrom(os.Getenv) }

// LoadFrom is Load with an injectable lookup function (used by tests).
func LoadFrom(getenv func(string) string) (*Config, error) {
	p := &parser{getenv: getenv}

	llmBase := p.str("LLM_BASE_URL", "")
	cfg := &Config{
		Addr:              p.str("HTTP_ADDR", ":8080"),
		ReadHeaderTimeout: p.dur("HTTP_READ_HEADER_TIMEOUT", 5*time.Second),
		ReadTimeout:       p.dur("HTTP_READ_TIMEOUT", 10*time.Second),
		WriteTimeout:      p.dur("HTTP_WRITE_TIMEOUT", 30*time.Second),
		IdleTimeout:       p.dur("HTTP_IDLE_TIMEOUT", 120*time.Second),
		ShutdownTimeout:   p.dur("HTTP_SHUTDOWN_TIMEOUT", 20*time.Second),
		MaxBodyBytes:      p.bytes("HTTP_MAX_BODY_BYTES", 1<<20),
		RequestDeadline:   p.dur("REQUEST_DEADLINE", 6*time.Second),

		APIKeys:     p.list("API_KEY", nil),
		AdminKey:    p.str("ADMIN_KEY", ""),
		KeyCacheTTL: p.dur("KEY_CACHE_TTL", 30*time.Second),
		KeyPrefix:   p.str("KEY_PREFIX", "tvly-"),
		MaxAPIKeys:  p.int("MAX_API_KEYS", 500),

		CleanEnabled:            p.boolean("CLEAN_ENABLED", true),
		CleanMaxTokenChars:      p.int("CLEAN_MAX_TOKEN_CHARS", 2000),
		CleanLinkDensity:        p.float("CLEAN_LINK_DENSITY", 0.5),
		CleanMinAlpha:           p.float("CLEAN_MIN_ALPHA", 0.4),
		CleanCTAPhrasesFile:     p.str("CLEAN_CTA_PHRASES_FILE", ""),
		MinResultScore:          p.float("MIN_RESULT_SCORE", 0.10),
		MinRelativeScore:        p.float("MIN_RELATIVE_SCORE", 0.05),
		SnippetMinRelativeScore: p.float("SNIPPET_MIN_RELATIVE_SCORE", 0.02),
		SnippetFallback:         p.boolean("SNIPPET_FALLBACK", true),
		SnippetMaxChars:         p.int("SNIPPET_MAX_CHARS", 1500),
		SnippetAdvancedChars:    p.int("SNIPPET_MAX_CHARS_ADVANCED", 3000),
		RawContentMaxChars:      p.int("RAW_CONTENT_MAX_CHARS", 60000),
		CacheVersion:            p.str("CACHE_VERSION", "7"),

		RedisURL:         p.str("REDIS_URL", "redis://redis:6379/0"),
		RedisTimeout:     p.dur("REDIS_TIMEOUT", 250*time.Millisecond),
		CacheTTL:         p.dur("CACHE_TTL", 15*time.Minute),
		ExtractCacheTTL:  p.dur("EXTRACT_CACHE_TTL", 24*time.Hour),
		NegativeCacheTTL: p.dur("NEGATIVE_CACHE_TTL", 5*time.Minute),
		LRUEntries:       p.int("LRU_ENTRIES", 2000),

		SearxURL:              p.str("SEARXNG_URL", "http://searxng:8080"),
		SearxProxyURL:         p.str("SEARXNG_PROXY_URL", ""),
		SearchEngines:         p.list("SEARCH_ENGINES", []string{"bing", "duckduckgo", "yahoo", "brave"}),
		SearchEnginesPerQuery: p.int("SEARCH_ENGINES_PER_QUERY", 2),
		SearchEngineCooldown:  p.dur("SEARCH_ENGINE_COOLDOWN", 2*time.Minute),
		SearxTimeout:          p.dur("SEARXNG_TIMEOUT", 2500*time.Millisecond),
		SearxCandidatePad:     p.int("SEARXNG_CANDIDATE_PAD", 8),
		SearxMaxConns:         p.int("SEARXNG_MAX_CONNS", 64),
		SearxBreaker: BreakerConfig{
			MaxRequests: uint32(p.int("SEARXNG_BREAKER_MAX_REQUESTS", 3)),
			Interval:    p.dur("SEARXNG_BREAKER_INTERVAL", 30*time.Second),
			Timeout:     p.dur("SEARXNG_BREAKER_TIMEOUT", 10*time.Second),
		},

		FetchBasicTimeout:    p.dur("FETCH_BASIC_TIMEOUT", 2*time.Second),
		FetchAdvancedTimeout: p.dur("FETCH_ADVANCED_TIMEOUT", 4*time.Second),
		FetchTotalTimeout:    p.dur("FETCH_TOTAL_TIMEOUT", 5*time.Second),
		FetchMaxBytes:        p.bytes("FETCH_MAX_BYTES", 5<<20),
		FetchConcurrency:     p.int("FETCH_CONCURRENCY", 12),
		FetchUserAgent:       p.str("FETCH_USER_AGENT", defaultUA),
		BrowserURL:           p.str("BROWSER_URL", "ws://browser:9222"),
		BrowserMaxTabs:       p.int("BROWSER_MAX_TABS", 8),
		BrowserIdleTimeout:   p.dur("BROWSER_IDLE_TIMEOUT", 3*time.Second),
		BrowserBreaker: BreakerConfig{
			MaxRequests: uint32(p.int("BROWSER_BREAKER_MAX_REQUESTS", 2)),
			Interval:    p.dur("BROWSER_BREAKER_INTERVAL", 30*time.Second),
			Timeout:     p.dur("BROWSER_BREAKER_TIMEOUT", 15*time.Second),
		},
		PDFEnabled:  p.onoff("PDF_ENABLED", true),
		PDFMaxPages: p.int("PDF_MAX_PAGES", 200),
		PDFMaxBytes: p.bytes("PDF_MAX_BYTES", 20<<20),

		BrowseEnabled:      p.onoff("BROWSE_ENABLED", true),
		BrowseMaxSteps:     p.int("BROWSE_MAX_STEPS", 12),
		BrowseBudget:       p.dur("BROWSE_BUDGET", 45*time.Second),
		BrowseMaxBytes:     p.bytes("BROWSE_MAX_BYTES", 2<<20),
		BrowseAllowedHosts: p.list("BROWSE_ALLOWED_HOSTS", nil),
		BrowseMaxSessions:  p.int("BROWSE_MAX_SESSIONS", 2),

		ScreenshotEnabled:  p.onoff("SCREENSHOT_ENABLED", true),
		ScreenshotTTL:      p.dur("SCREENSHOT_TTL", 10*time.Minute),
		ScreenshotTimeout:  p.dur("SCREENSHOT_TIMEOUT", 20*time.Second),
		ScreenshotMaxBytes: p.bytes("SCREENSHOT_MAX_BYTES", 8<<20),

		RerankProvider:    strings.ToLower(p.str("RERANK_PROVIDER", "tei")),
		TEIURL:            p.str("TEI_URL", "http://reranker:80"),
		TEITimeout:        p.dur("TEI_TIMEOUT", 1500*time.Millisecond),
		TEIMaxBatch:       p.int("TEI_MAX_BATCH", 32),
		TEIParallelism:    p.int("TEI_PARALLELISM", 4),
		TEIModel:          p.str("TEI_MODEL", "BAAI/bge-reranker-v2-m3"),
		IdempotencyTTL:    p.dur("IDEMPOTENCY_TTL", 24*time.Hour),
		ChunkTokens:       p.int("CHUNK_TOKENS", 350),
		ChunkOverlap:      p.int("CHUNK_OVERLAP", 50),
		MaxChunksPerPage:  p.int("MAX_CHUNKS_PER_PAGE", 24),
		MaxChunksTotal:    p.int("MAX_CHUNKS_TOTAL", 200),
		CharsPerToken:     p.float("CHARS_PER_TOKEN", 4.0),
		TokenSafetyMargin: p.float("TOKEN_SAFETY_MARGIN", 1.15),
		TEIBreaker: BreakerConfig{
			MaxRequests: uint32(p.int("TEI_BREAKER_MAX_REQUESTS", 5)),
			Interval:    p.dur("TEI_BREAKER_INTERVAL", 30*time.Second),
			Timeout:     p.dur("TEI_BREAKER_TIMEOUT", 10*time.Second),
		},

		ProxyMode:             p.str("PROXY_MODE", "off"),
		ProxyEndpoint:         p.str("PROXY_ENDPOINT", ""),
		ProxyStickyTemplate:   p.str("PROXY_STICKY_TEMPLATE", ""),
		ProxyListFile:         p.str("PROXY_LIST_FILE", ""),
		ProxyPolicy:           p.str("PROXY_POLICY", "direct_first"),
		ProxyHostRulesFile:    p.str("PROXY_HOST_RULES", ""),
		ProxyConnectTimeout:   p.dur("PROXY_CONNECT_TIMEOUT", 2*time.Second),
		ProxyFetchExtra:       p.dur("PROXY_FETCH_TIMEOUT_EXTRA", time.Second),
		ProxyMaxRetries:       p.int("PROXY_MAX_RETRIES", 1),
		ProxyMaxConnsPerProxy: p.int("PROXY_MAX_CONNS_PER_PROXY", 64),
		ProxyHostMemoryTTL:    p.dur("PROXY_HOST_MEMORY_TTL", time.Hour),
		ProxySearXNG:          p.onoff("PROXY_SEARXNG", false),
		ProxyTLSInsecure:      p.boolean("PROXY_TLS_INSECURE", false),
		PIIBlock:              p.onoff("PII_BLOCK", true),
		InjectionScan:         p.onoff("INJECTION_SCAN", true),
		InjectionBlock:        p.onoff("INJECTION_BLOCK", false),
		SnapshotTTL:           p.dur("SNAPSHOT_TTL", 30*24*time.Hour),

		RateLimitRPS:        p.float("RATE_LIMIT_RPS", 10),
		RateLimitBurst:      p.int("RATE_LIMIT_BURST", 20),
		KeyCrawlConcurrency: p.int("KEY_CRAWL_CONCURRENCY", 2),
		RateLimitBackend:    strings.ToLower(p.str("RATE_LIMIT_BACKEND", "local")),
		ReplicaID:           p.str("REPLICA_ID", ""),
		PostgresURL:         p.str("POSTGRES_URL", ""),
		KeyStoreBackend:     strings.ToLower(p.str("KEY_STORE", "redis")),
		CreditLimit:         p.int("CREDIT_LIMIT", 0),
		CreditLimitPeriod:   strings.ToLower(p.str("CREDIT_LIMIT_PERIOD", "all")),
		CreditLimitMonthly:  p.int("CREDIT_LIMIT_MONTHLY", 0),
		AllowPrivateIPs:     p.boolean("ALLOW_PRIVATE_IPS", false),
		SSRFAllowlist:       p.list("SSRF_ALLOWLIST", nil),
		MaxRedirects:        p.int("MAX_REDIRECTS", 5),

		LLMBaseURL:         llmBase,
		LLMAPIKey:          p.str("LLM_API_KEY", ""),
		LLMModel:           p.str("LLM_MODEL", "Qwen3.8-27B-FP8"),
		LLMContextTokens:   p.int("LLM_CONTEXT_TOKENS", 32768),
		LLMMaxOutputTokens: p.int("LLM_MAX_OUTPUT_TOKENS", 2048),
		LLMTimeout:         p.dur("LLM_TIMEOUT", 180*time.Second),
		LLMConnectTimeout:  p.dur("LLM_CONNECT_TIMEOUT", 5*time.Second),
		LLMHealthTimeout:   p.dur("LLM_HEALTH_TIMEOUT", 5*time.Second),
		LLMAnswerTimeout:   p.dur("LLM_ANSWER_TIMEOUT", 1500*time.Millisecond),
		LLMMaxConcurrency:  p.int("LLM_MAX_CONCURRENCY", 2),
		LLMThinking:        p.str("LLM_THINKING", "auto"),
		LLMCAFile:          p.str("LLM_CA_FILE", ""),
		ExtractLLM:         p.onoff("EXTRACT_LLM", true),
		ExtractLLMTimeout:  p.dur("EXTRACT_LLM_TIMEOUT", 20*time.Second),

		ResearchEnabled:          p.boolean("RESEARCH_ENABLED", llmBase != ""),
		ResearchWorkers:          p.int("RESEARCH_WORKERS", 2),
		ResearchQueue:            p.int("RESEARCH_QUEUE", 16),
		ResearchResultTTL:        p.dur("RESEARCH_RESULT_TTL", 24*time.Hour),
		ResearchJobTTL:           p.dur("RESEARCH_JOB_TTL", 30*time.Minute),
		ResearchMaxJobs:          p.int("RESEARCH_MAX_JOBS", 500),
		ResearchMaxJobsPerKey:    p.int("RESEARCH_MAX_JOBS_PER_KEY", 2),
		ResearchDeadlineMini:     p.dur("RESEARCH_DEADLINE_MINI", 90*time.Second),
		ResearchDeadlinePro:      p.dur("RESEARCH_DEADLINE_PRO", 300*time.Second),
		ResearchSynthesisTimeout: p.dur("RESEARCH_SYNTHESIS_TIMEOUT", 180*time.Second),
		ResearchMaxLLMCallsMini:  p.int("RESEARCH_MAX_LLM_CALLS_MINI", 12),
		ResearchMaxLLMCallsPro:   p.int("RESEARCH_MAX_LLM_CALLS_PRO", 40),
		ResearchMaxPagesMini:     p.int("RESEARCH_MAX_PAGES_MINI", 8),
		ResearchMaxPagesPro:      p.int("RESEARCH_MAX_PAGES_PRO", 20),
		ResearchCreateStatus:     p.int("RESEARCH_CREATE_STATUS", 200),
		ResearchMaxTokensMini:    p.int("RESEARCH_MAX_TOKENS_MINI", 40000),
		ResearchMaxTokensPro:     p.int("RESEARCH_MAX_TOKENS_PRO", 120000),

		SemanticEnabled:  p.onoff("SEMANTIC_ENABLED", true),
		EmbeddingsURL:    p.str("EMBEDDINGS_URL", ""),
		EmbeddingsModel:  p.str("EMBEDDINGS_MODEL", "text-embedding-3-small"),
		EmbeddingsAPIKey: p.str("EMBEDDINGS_API_KEY", ""),
		SemanticWeight:   p.float("SEMANTIC_WEIGHT", 0.35),
		SemanticIndexTTL: p.dur("SEMANTIC_INDEX_TTL", 24*time.Hour),
		SemanticMaxDocs:  p.int("SEMANTIC_MAX_DOCS", 5000),
		VectorStore:      strings.ToLower(p.str("VECTOR_STORE", "memory")),
		VectorPath:       p.str("VECTOR_PATH", ""),

		IndexEnabled:  p.onoff("INDEX_ENABLED", false),
		IndexPath:     p.str("INDEX_PATH", ""),
		IndexMaxPages: p.int("INDEX_MAX_PAGES", 50000),

		LogLevel:     p.level("LOG_LEVEL", slog.LevelInfo),
		MetricsAddr:  p.str("METRICS_ADDR", "127.0.0.1:9090"),
		PprofAddr:    p.str("PPROF_ADDR", "127.0.0.1:6060"),
		OTelEnabled:  p.boolean("OTEL_ENABLED", false),
		OTelEndpoint: p.str("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		OTelInsecure: p.boolean("OTEL_EXPORTER_OTLP_INSECURE", true),
		ServiceName:  p.str("SERVICE_NAME", "tavilyd"),
	}

	cfg.validate(p)
	if err := errors.Join(p.errs...); err != nil {
		return nil, err
	}
	return cfg, nil
}

const defaultUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

func (c *Config) validate(p *parser) {
	if c.Addr == "" {
		p.fail("HTTP_ADDR must not be empty")
	} else if _, _, err := net.SplitHostPort(c.Addr); err != nil {
		p.fail("HTTP_ADDR must be host:port: %v", err)
	}
	switch c.CreditLimitPeriod {
	case "", "all", "lifetime":
	case "month", "monthly":
	default:
		p.fail("CREDIT_LIMIT_PERIOD must be one of: all, month")
	}
	if c.CreditLimit < 0 {
		p.fail("CREDIT_LIMIT must be >= 0; 0 disables the quota")
	}
	if c.CreditLimitMonthly < 0 {
		p.fail("CREDIT_LIMIT_MONTHLY must be >= 0")
	}
	if c.CreditLimitPeriod == "month" && c.CreditLimitMonthly <= 0 {
		p.fail("CREDIT_LIMIT_PERIOD=month needs CREDIT_LIMIT_MONTHLY > 0")
	}
	if c.MaxBodyBytes <= 0 {
		p.fail("HTTP_MAX_BODY_BYTES must be > 0")
	}
	if c.RequestDeadline <= 0 || c.RequestDeadline > 60*time.Second {
		p.fail("REQUEST_DEADLINE must be in (0, 60s]")
	}
	if c.ShutdownTimeout <= 0 {
		p.fail("HTTP_SHUTDOWN_TIMEOUT must be > 0")
	}
	if c.CacheTTL <= 0 || c.ExtractCacheTTL <= 0 || c.NegativeCacheTTL <= 0 {
		p.fail("cache TTLs must be > 0")
	}
	if c.LRUEntries < 0 {
		p.fail("LRU_ENTRIES must be >= 0")
	}
	if c.MinResultScore < 0 || c.MinResultScore > 1 {
		p.fail("MIN_RESULT_SCORE must be within [0,1]")
	}
	if c.MinRelativeScore < 0 || c.MinRelativeScore > 1 {
		p.fail("MIN_RELATIVE_SCORE must be within [0,1]")
	}
	if c.SnippetMinRelativeScore < 0 || c.SnippetMinRelativeScore > 1 {
		p.fail("SNIPPET_MIN_RELATIVE_SCORE must be within [0,1]")
	}
	if c.SnippetMaxChars < 200 || c.SnippetAdvancedChars < c.SnippetMaxChars {
		p.fail("SNIPPET_MAX_CHARS must be >= 200 and SNIPPET_MAX_CHARS_ADVANCED >= SNIPPET_MAX_CHARS")
	}
	if c.RawContentMaxChars < 1000 {
		p.fail("RAW_CONTENT_MAX_CHARS must be >= 1000")
	}
	if c.CleanMaxTokenChars < 50 {
		p.fail("CLEAN_MAX_TOKEN_CHARS must be >= 50")
	}
	if c.CleanLinkDensity < 0 || c.CleanLinkDensity > 1 {
		p.fail("CLEAN_LINK_DENSITY must be within [0,1]")
	}
	if c.CleanMinAlpha < 0 || c.CleanMinAlpha > 1 {
		p.fail("CLEAN_MIN_ALPHA must be within [0,1]")
	}
	if strings.TrimSpace(c.CacheVersion) == "" {
		p.fail("CACHE_VERSION must not be empty")
	}
	if c.CleanCTAPhrasesFile != "" {
		raw, err := os.ReadFile(c.CleanCTAPhrasesFile)
		if err != nil {
			p.fail("CLEAN_CTA_PHRASES_FILE: %v", err)
		} else {
			for _, line := range strings.Split(string(raw), "\n") {
				if phrase := strings.TrimSpace(line); phrase != "" && !strings.HasPrefix(phrase, "#") {
					c.CleanCTAPhrases = append(c.CleanCTAPhrases, phrase)
				}
			}
		}
	}
	if u, err := url.Parse(c.RedisURL); err != nil || (u.Scheme != "redis" && u.Scheme != "rediss") {
		p.fail("REDIS_URL must be a redis:// or rediss:// URL")
	}
	if u, err := url.Parse(c.SearxURL); err != nil || u.Host == "" {
		p.fail("SEARXNG_URL must be an absolute URL")
	}
	if c.SearxProxyURL != "" {
		if u, err := url.Parse(c.SearxProxyURL); err != nil || u.Host == "" {
			p.fail("SEARXNG_PROXY_URL must be an absolute URL when set")
		}
	}
	if c.SearxCandidatePad < 0 || c.SearxCandidatePad > 20 {
		p.fail("SEARXNG_CANDIDATE_PAD must be within [0,20]")
	}
	if c.FetchConcurrency < 1 || c.FetchConcurrency > 512 {
		p.fail("FETCH_CONCURRENCY must be within [1,512]")
	}
	if c.BrowserMaxTabs < 1 || c.BrowserMaxTabs > 64 {
		p.fail("BROWSER_MAX_TABS must be within [1,64]")
	}
	// Checked even when BROWSE_ENABLED is off: these are typos, and a startup
	// failure names them, whereas the first agent step is silent.
	if c.BrowseMaxSteps < 1 || c.BrowseMaxSteps > 50 {
		p.fail("BROWSE_MAX_STEPS must be within [1,50]")
	}
	if c.BrowseBudget < 5*time.Second || c.BrowseBudget > 5*time.Minute {
		p.fail("BROWSE_BUDGET must be within [5s,5m]")
	}
	if c.BrowseMaxBytes < 1<<10 || c.BrowseMaxBytes > 8<<20 {
		p.fail("BROWSE_MAX_BYTES must be within [1KiB,8MiB]")
	}
	if c.BrowseMaxSessions < 1 || c.BrowseMaxSessions > 32 {
		p.fail("BROWSE_MAX_SESSIONS must be within [1,32]")
	}
	for _, entry := range c.BrowseAllowedHosts {
		if err := validateHostEntry(entry); err != nil {
			p.fail("BROWSE_ALLOWED_HOSTS entry %q: %v", entry, err)
		}
	}
	// Checked even when SCREENSHOT_ENABLED is off, for the same reason as the
	// BROWSE_* values above: a typo is named at startup instead of at the first
	// request that happens to need the value.
	if c.ScreenshotTTL < 0 || c.ScreenshotTTL > 24*time.Hour {
		p.fail("SCREENSHOT_TTL must be within [0,24h]; 0 disables screenshot caching")
	}
	if c.ScreenshotTimeout < 5*time.Second || c.ScreenshotTimeout > 60*time.Second {
		p.fail("SCREENSHOT_TIMEOUT must be within [5s,60s]")
	}
	if c.ScreenshotMaxBytes < 64<<10 || c.ScreenshotMaxBytes > 16<<20 {
		p.fail("SCREENSHOT_MAX_BYTES must be within [64KiB,16MiB]")
	}
	if c.FetchBasicTimeout <= 0 || c.FetchAdvancedTimeout <= 0 || c.FetchTotalTimeout <= 0 {
		p.fail("fetch timeouts must be > 0")
	}
	if c.FetchMaxBytes < 64<<10 {
		p.fail("FETCH_MAX_BYTES must be >= 64KiB")
	}
	// Checked even when PDF_ENABLED is off: a bad number is a typo, and the
	// startup error names it, whereas the first PDF is silent.
	if c.PDFMaxPages < 0 || c.PDFMaxPages > 2000 {
		p.fail("PDF_MAX_PAGES must be within [0,2000]; 0 reads every page")
	}
	if c.PDFMaxBytes < 1<<20 || c.PDFMaxBytes > 100<<20 {
		p.fail("PDF_MAX_BYTES must be within [1MiB,100MiB]")
	}
	// An unknown provider name is a typo, and the startup error names it instead
	// of the server silently ranking with the wrong backend. TEI_URL is checked
	// even with RERANK_PROVIDER=none because it still has to be a parseable URL
	// if the operator later switches back to "tei".
	switch c.RerankProvider {
	case "tei", "none":
	default:
		p.fail("RERANK_PROVIDER must be one of: tei, none")
	}
	if u, err := url.Parse(c.TEIURL); err != nil || u.Host == "" {
		p.fail("TEI_URL must be an absolute URL")
	}
	if c.TEIMaxBatch < 1 || c.TEIMaxBatch > 1024 {
		p.fail("TEI_MAX_BATCH must be within [1,1024]")
	}
	if c.TEIParallelism < 1 || c.TEIParallelism > 64 {
		p.fail("TEI_PARALLELISM must be within [1,64]")
	}
	if c.IdempotencyTTL < 0 || c.IdempotencyTTL > 30*24*time.Hour {
		p.fail("IDEMPOTENCY_TTL must be within [0,720h]; 0 disables idempotent replay")
	}
	if c.ChunkTokens < 50 || c.ChunkTokens > 4096 {
		p.fail("CHUNK_TOKENS must be within [50,4096]")
	}
	if c.ChunkOverlap < 0 || c.ChunkOverlap >= c.ChunkTokens {
		p.fail("CHUNK_OVERLAP must be >= 0 and < CHUNK_TOKENS")
	}
	if c.MaxChunksPerPage < 1 || c.MaxChunksTotal < 1 || c.MaxChunksTotal < c.MaxChunksPerPage {
		p.fail("MAX_CHUNKS_TOTAL must be >= MAX_CHUNKS_PER_PAGE >= 1")
	}
	if c.CharsPerToken <= 0 || c.TokenSafetyMargin < 1 {
		p.fail("CHARS_PER_TOKEN must be > 0 and TOKEN_SAFETY_MARGIN >= 1")
	}
	if c.RateLimitRPS < 0 || c.RateLimitBurst < 1 {
		p.fail("RATE_LIMIT_RPS must be >= 0 and RATE_LIMIT_BURST >= 1")
	}
	switch c.KeyStoreBackend {
	case "redis", "postgres":
	default:
		p.fail("KEY_STORE must be one of: redis, postgres")
	}
	if c.KeyStoreBackend == "postgres" && c.PostgresURL == "" {
		// Defaulting to the local socket would work on a developer machine and fail
		// on the first restart in production, which is the wrong time to find out.
		p.fail("POSTGRES_URL is required when KEY_STORE=postgres")
	}
	switch c.RateLimitBackend {
	case "local", "redis":
	default:
		p.fail("RATE_LIMIT_BACKEND must be one of: local, redis")
	}
	if c.KeyCrawlConcurrency < 0 || c.KeyCrawlConcurrency > 64 {
		// 64 simultaneous crawls from one key is already far past what the fetch
		// pool and the browser budget can serve; a larger number is a typo, not a plan.
		p.fail("KEY_CRAWL_CONCURRENCY must be between 0 and 64 (0 disables the cap)")
	}
	if c.AdminKey != "" && len(c.AdminKey) < 16 {
		// The admin credential can mint keys for every customer, so a short one is
		// a configuration error, not a warning. Records are stored in REDIS_URL,
		// which already has a default, so there is nothing else to check here.
		p.fail("ADMIN_KEY must be at least 16 characters: it can mint keys for every customer")
	}
	if c.KeyCacheTTL <= 0 || c.KeyCacheTTL > 15*time.Minute {
		p.fail("KEY_CACHE_TTL must be > 0 and <= 15m")
	}
	if c.MaxAPIKeys < 1 || c.MaxAPIKeys > 100000 {
		p.fail("MAX_API_KEYS must be between 1 and 100000")
	}
	if c.KeyPrefix == "" {
		p.fail("KEY_PREFIX must not be empty")
	}
	switch c.ProxyMode {
	case "off", "rotating", "list":
	default:
		p.fail("PROXY_MODE must be one of: off, rotating, list")
	}
	switch c.ProxyPolicy {
	case "direct_first", "proxy_first", "always":
	default:
		p.fail("PROXY_POLICY must be one of: direct_first, proxy_first, always")
	}
	if c.ProxyMode == "rotating" {
		if c.ProxyEndpoint == "" {
			p.fail("PROXY_ENDPOINT is required when PROXY_MODE=rotating")
		} else if u, err := url.Parse(c.ProxyEndpoint); err != nil || u.Host == "" ||
			(u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
			p.fail("PROXY_ENDPOINT must be an http(s):// or socks5:// URL with a host")
		}
	}
	if c.ProxyMode == "list" {
		if c.ProxyListFile == "" {
			p.fail("PROXY_LIST_FILE is required when PROXY_MODE=list")
		} else if _, err := os.Stat(c.ProxyListFile); err != nil {
			p.fail("PROXY_LIST_FILE: %v", err)
		}
	}
	if c.ProxyHostRulesFile != "" {
		if _, err := os.Stat(c.ProxyHostRulesFile); err != nil {
			p.fail("PROXY_HOST_RULES: %v", err)
		}
	}
	if c.ProxyMaxRetries < 0 || c.ProxyMaxRetries > 3 {
		p.fail("PROXY_MAX_RETRIES must be within [0,3]")
	}
	if c.ProxyMaxConnsPerProxy < 1 {
		p.fail("PROXY_MAX_CONNS_PER_PROXY must be >= 1")
	}
	if c.ProxyConnectTimeout <= 0 || c.ProxyHostMemoryTTL <= 0 {
		p.fail("PROXY_CONNECT_TIMEOUT and PROXY_HOST_MEMORY_TTL must be > 0")
	}
	if c.ResearchEnabled && c.LLMBaseURL != "" {
		if u, err := url.Parse(c.LLMBaseURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			p.fail("LLM_BASE_URL must be an http(s) URL")
		}
	}
	switch strings.ToLower(c.LLMThinking) {
	case "auto", "on", "off":
	default:
		p.fail("LLM_THINKING must be auto|on|off")
	}
	if c.LLMContextTokens < 1024 || c.LLMMaxOutputTokens < 128 || c.LLMMaxOutputTokens >= c.LLMContextTokens {
		p.fail("LLM_CONTEXT_TOKENS must be >=1024 and LLM_MAX_OUTPUT_TOKENS in [128, context)")
	}
	if c.LLMConnectTimeout <= 0 || c.LLMConnectTimeout > 30*time.Second {
		p.fail("LLM_CONNECT_TIMEOUT must be within (0,30s]")
	}
	if c.LLMHealthTimeout < 500*time.Millisecond || c.LLMHealthTimeout > 30*time.Second {
		p.fail("LLM_HEALTH_TIMEOUT must be within [500ms,30s]")
	}
	if c.LLMAnswerTimeout < 200*time.Millisecond || c.LLMAnswerTimeout > 10*time.Second {
		p.fail("LLM_ANSWER_TIMEOUT must be within [200ms,10s]")
	}
	if c.LLMMaxConcurrency < 1 || c.LLMMaxConcurrency > 16 {
		p.fail("LLM_MAX_CONCURRENCY must be within [1,16]")
	}
	if c.ExtractLLMTimeout < time.Second || c.ExtractLLMTimeout > time.Minute {
		p.fail("EXTRACT_LLM_TIMEOUT must be within [1s,60s]")
	}
	if c.ResearchCreateStatus != 200 && c.ResearchCreateStatus != 201 {
		p.fail("RESEARCH_CREATE_STATUS must be 200 or 201")
	}
	// Checked even when research is disabled: these are typos, and a startup
	// failure names them, whereas the first eviction is silent.
	if c.ResearchJobTTL < 0 {
		p.fail("RESEARCH_JOB_TTL must not be negative")
	} else if c.ResearchJobTTL > 0 && c.ResearchJobTTL < time.Minute {
		p.fail("RESEARCH_JOB_TTL must be at least 1m (or 0 to disable time-based eviction)")
	}
	if c.ResearchMaxJobs < 0 || c.ResearchMaxJobs > 100000 {
		p.fail("RESEARCH_MAX_JOBS must be between 0 and 100000 (0 disables the cap)")
	}
	if c.ResearchEnabled {
		if c.LLMBaseURL == "" {
			p.fail("LLM_BASE_URL is required when RESEARCH_ENABLED=true")
		}
		if c.ResearchWorkers < 1 || c.ResearchWorkers > 16 {
			p.fail("RESEARCH_WORKERS must be within [1,16]")
		}
		if c.ResearchQueue < 1 || c.ResearchMaxJobsPerKey < 1 {
			p.fail("RESEARCH_QUEUE and RESEARCH_MAX_JOBS_PER_KEY must be >= 1")
		}
		if c.ResearchDeadlineMini <= 0 || c.ResearchDeadlinePro < c.ResearchDeadlineMini {
			p.fail("research deadlines must be > 0 and PRO >= MINI")
		}
		if c.ResearchSynthesisTimeout < 10*time.Second || c.ResearchSynthesisTimeout > 30*time.Minute {
			p.fail("RESEARCH_SYNTHESIS_TIMEOUT must be within [10s,30m]")
		}
	}
	if c.MaxRedirects < 0 || c.MaxRedirects > 20 {
		p.fail("MAX_REDIRECTS must be within [0,20]")
	}
	if c.SemanticWeight < 0 || c.SemanticWeight > 1 {
		p.fail("SEMANTIC_WEIGHT must be within [0,1]")
	}
	if c.SemanticIndexTTL <= 0 || c.SemanticIndexTTL > 30*24*time.Hour {
		p.fail("SEMANTIC_INDEX_TTL must be within (0,720h]")
	}
	if c.SemanticMaxDocs < 1 || c.SemanticMaxDocs > 1000000 {
		p.fail("SEMANTIC_MAX_DOCS must be between 1 and 1000000")
	}
	// Checked even when the index is off: these are typos, and the startup error
	// names them while an eviction at run time is silent.
	if c.IndexMaxPages < 100 || c.IndexMaxPages > 1000000 {
		p.fail("INDEX_MAX_PAGES must be between 100 and 1000000")
	}
	if c.IndexEnabled && c.IndexPath == "" {
		p.fail("INDEX_PATH is required when INDEX_ENABLED=on")
	}
	if c.IndexEnabled {
		// Fail on a path whose directory does not exist: the index would come up
		// empty on every restart and lose every seed without a single error. Only
		// checked when on, so a value left in the environment for a disabled
		// feature cannot stop the server.
		dir := filepath.Dir(c.IndexPath)
		if info, err := os.Stat(dir); err != nil {
			p.fail("INDEX_PATH directory: %v", err)
		} else if !info.IsDir() {
			p.fail("INDEX_PATH directory %q is not a directory", dir)
		}
		if info, err := os.Stat(c.IndexPath); err == nil && info.IsDir() {
			p.fail("INDEX_PATH must be a file, not a directory")
		}
	}
	switch c.VectorStore {
	case "memory", "file":
	default:
		p.fail("VECTOR_STORE must be one of: memory, file")
	}
	if c.VectorStore == "file" {
		if c.VectorPath == "" {
			p.fail("VECTOR_PATH is required when VECTOR_STORE=file")
		} else if info, err := os.Stat(c.VectorPath); err == nil && info.IsDir() {
			p.fail("VECTOR_PATH must name a file, not the directory %s", c.VectorPath)
		}
	}
	if c.EmbeddingsURL != "" {
		if u, err := url.Parse(c.EmbeddingsURL); err != nil || u.Host == "" ||
			(u.Scheme != "http" && u.Scheme != "https") {
			p.fail("EMBEDDINGS_URL must be an http(s) URL; leave it empty for the built-in offline hash embedder")
		}
	}
	for _, entry := range c.SSRFAllowlist {
		e := strings.TrimSpace(entry)
		if e == "" {
			continue
		}
		if strings.Contains(e, "/") {
			if _, _, err := net.ParseCIDR(e); err != nil {
				p.fail("SSRF_ALLOWLIST entry %q is not a CIDR", entry)
			}
			continue
		}
		if net.ParseIP(e) == nil && (strings.ContainsAny(e, " /?#") || !strings.Contains(e, ".")) {
			p.fail("SSRF_ALLOWLIST entry %q is not an IP, CIDR or hostname", entry)
		}
	}
	for name, b := range map[string]BreakerConfig{
		"SEARXNG": c.SearxBreaker, "TEI": c.TEIBreaker, "BROWSER": c.BrowserBreaker,
	} {
		if b.Interval <= 0 || b.Timeout <= 0 {
			p.fail("%s_BREAKER interval/timeout must be > 0", name)
		}
	}
}

// Redacted returns a copy safe to log: secrets are replaced by their length.
func (c *Config) Redacted() map[string]any {
	keys := make([]string, len(c.APIKeys))
	for i, k := range c.APIKeys {
		keys[i] = fmt.Sprintf("len=%d", len(k))
	}
	return map[string]any{
		"addr": c.Addr, "request_deadline": c.RequestDeadline.String(),
		"api_keys": keys, "searxng": c.SearxURL, "tei": c.TEIURL, "rerank_provider": c.RerankProvider,
		"browser": c.BrowserURL, "redis": strings.SplitN(c.RedisURL, "@", 2)[len(strings.SplitN(c.RedisURL, "@", 2))-1],
		"fetch_concurrency": c.FetchConcurrency, "browser_max_tabs": c.BrowserMaxTabs,
		"extract_llm": c.ExtractLLM, "extract_llm_timeout": c.ExtractLLMTimeout.String(),
		"pdf_enabled": c.PDFEnabled, "pdf_max_pages": c.PDFMaxPages, "pdf_max_bytes": c.PDFMaxBytes,
		"proxy_mode": c.ProxyMode, "proxy_policy": c.ProxyPolicy, "pii_block": c.PIIBlock,
		// The browsing runtime is logged in full: none of these values is a
		// secret, and a wrong host allowlist is the first thing to check when
		// an agent reports that a step was refused.
		"browse_enabled": c.BrowseEnabled, "browse_max_steps": c.BrowseMaxSteps,
		"browse_budget": c.BrowseBudget.String(), "browse_max_bytes": c.BrowseMaxBytes,
		"browse_allowed_hosts": c.BrowseAllowedHosts, "browse_max_sessions": c.BrowseMaxSessions,
		// Screenshot knobs are not secrets, and a 503 on /screenshot is usually a
		// wrong SCREENSHOT_ENABLED/BROWSER_URL pair: log both halves of the answer.
		"screenshot_enabled": c.ScreenshotEnabled, "screenshot_ttl": c.ScreenshotTTL.String(),
		"screenshot_timeout": c.ScreenshotTimeout.String(), "screenshot_max_bytes": c.ScreenshotMaxBytes,
		// The embeddings URL and model are safe to log; EMBEDDINGS_API_KEY is
		// never included, only whether one is set, and credentials embedded in
		// the URL are stripped because a token in a URL is still a token.
		"semantic_enabled": c.SemanticEnabled, "embeddings": redactURLCredentials(c.EmbeddingsURL),
		"embeddings_model": c.EmbeddingsModel, "embeddings_auth": c.EmbeddingsAPIKey != "",
		// The index path is an operator-supplied file name, not a credential, and
		// it is the first thing to check when a seed does not survive a restart.
		"index_enabled": c.IndexEnabled, "index_path": c.IndexPath,
		"index_max_pages": c.IndexMaxPages,
		// The vector store choice is operator-facing, not secret: a wrong path is
		// the first thing to check when a restart comes back with an empty index.
		"vector_store": c.VectorStore, "vector_path": c.VectorPath, "vector_max_docs": c.SemanticMaxDocs,
	}
}

// validateHostEntry checks a BROWSE_ALLOWED_HOSTS entry: entries are hostnames
// only, because a scheme or a port in an allowlist entry is a second, weaker
// representation of the URL it is supposed to constrain.
//
// It mirrors browse.ValidateHostEntry: config cannot import browse (browse
// imports config), so the two rule sets are kept identical by their tests.
func validateHostEntry(entry string) error {
	switch {
	case entry == "":
		return errors.New("empty entry")
	case strings.Contains(entry, "://"):
		return errors.New("must be a hostname, not a URL")
	case strings.ContainsAny(entry, "/?#@ \t"):
		return errors.New("must be a hostname without path, credentials or spaces")
	case strings.Contains(entry, ":"):
		return errors.New("must be a hostname without a port")
	case strings.Contains(entry, "*"):
		return errors.New("wildcards are not supported; list each host")
	}
	return nil
}

// redactURLCredentials drops userinfo from a URL so a token smuggled into one
// does not reach the startup log line.
func redactURLCredentials(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}

type parser struct {
	getenv func(string) string
	errs   []error
}

func (p *parser) fail(format string, args ...any) {
	p.errs = append(p.errs, fmt.Errorf(format, args...))
}

func (p *parser) str(key, def string) string {
	if v := strings.TrimSpace(p.getenv(key)); v != "" {
		return v
	}
	return def
}

func (p *parser) int(key string, def int) int {
	raw := strings.TrimSpace(p.getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		p.fail("%s: %q is not an integer", key, raw)
		return def
	}
	return v
}

func (p *parser) float(key string, def float64) float64 {
	raw := strings.TrimSpace(p.getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		p.fail("%s: %q is not a number", key, raw)
		return def
	}
	return v
}

// onoff accepts on/off as well as true/false (PROXY_SEARXNG uses on|off).
func (p *parser) onoff(key string, def bool) bool {
	raw := strings.ToLower(strings.TrimSpace(p.getenv(key)))
	if raw == "" {
		return def
	}
	switch raw {
	case "on", "true", "1", "yes":
		return true
	case "off", "false", "0", "no":
		return false
	}
	p.fail("%s: %q is not on|off", key, raw)
	return def
}

func (p *parser) boolean(key string, def bool) bool {
	raw := strings.TrimSpace(p.getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		p.fail("%s: %q is not a boolean", key, raw)
		return def
	}
	return v
}

func (p *parser) dur(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(p.getenv(key))
	if raw == "" {
		return def
	}
	v, err := time.ParseDuration(raw)
	if err != nil {
		p.fail("%s: %q is not a duration (e.g. 1500ms, 6s)", key, raw)
		return def
	}
	return v
}

func (p *parser) bytes(key string, def int64) int64 {
	raw := strings.TrimSpace(p.getenv(key))
	if raw == "" {
		return def
	}
	const unit = int64(1 << 10)
	mult := unit
	switch strings.ToUpper(raw[len(raw)-1:]) {
	case "K":
		mult = unit
		raw = raw[:len(raw)-1]
	case "M":
		mult = unit * unit
		raw = raw[:len(raw)-1]
	case "G":
		mult = unit * unit * unit
		raw = raw[:len(raw)-1]
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		p.fail("%s: %q is not a byte size (e.g. 5242880, 5M)", key, raw)
		return def
	}
	return v * mult
}

func (p *parser) list(key string, def []string) []string {
	raw := strings.TrimSpace(p.getenv(key))
	if raw == "" {
		return def
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (p *parser) level(key string, def slog.Level) slog.Level {
	raw := strings.TrimSpace(p.getenv(key))
	if raw == "" {
		return def
	}
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(raw)); err != nil {
		p.fail("%s: %q is not a log level (debug|info|warn|error)", key, raw)
		return def
	}
	return lvl
}
