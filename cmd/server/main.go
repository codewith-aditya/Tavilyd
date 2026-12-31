// Command server runs the Tavily-compatible search and extract API.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	// Both are deprecated in favour of http.Server.Protocols; migrating changes how
	// cleartext HTTP/2 is negotiated and needs its own protocol test pass.
	//nolint:staticcheck // see above
	"golang.org/x/net/http2"
	//nolint:staticcheck // see above
	"golang.org/x/net/http2/h2c"

	"github.com/astralabs/tavilyd/internal/api"
	"github.com/astralabs/tavilyd/internal/browse"
	"github.com/astralabs/tavilyd/internal/cache"
	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/embed"
	"github.com/astralabs/tavilyd/internal/extract"
	"github.com/astralabs/tavilyd/internal/index"
	"github.com/astralabs/tavilyd/internal/llm"
	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/proxy"
	"github.com/astralabs/tavilyd/internal/rerank"
	"github.com/astralabs/tavilyd/internal/research"
	"github.com/astralabs/tavilyd/internal/screenshot"
	"github.com/astralabs/tavilyd/internal/search"
	"github.com/astralabs/tavilyd/internal/security"
	"github.com/astralabs/tavilyd/internal/usage"
	"github.com/astralabs/tavilyd/internal/vector"
)

// buildVersion is overridden at build time via -ldflags.
var buildVersion = api.Version

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "-healthcheck" || os.Args[1] == "--healthcheck") {
		os.Exit(healthcheck())
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

// healthcheck is the distroless-compatible container probe: it calls /livez on
// the local listener and exits 0/1.
func healthcheck() int {
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		port = "8080"
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/livez")
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<12))
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck: status %d\n", resp.StatusCode)
		return 1
	}
	return 0
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	log := observability.NewLogger(cfg.LogLevel, os.Stdout)
	slog.SetDefault(log)
	log.Info("starting tavilyd", "version", buildVersion, "config", cfg.Redacted())

	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	// Two lifetimes share this process and conflating them was a bug:
	//
	//   rootCtx    - background components (cache, extractor, research, tracing).
	//                Cancelled by SIGTERM, because they have to stop.
	//   requestCtx - the parent of every HTTP request. It must NOT be cancelled by
	//                SIGTERM. It used to be, which meant the signal aborted in-flight
	//                work before http.Server.Shutdown could drain it: every deploy
	//                ended a handful of crawls and searches mid-response instead of
	//                finishing them. It is cancelled when the drain window closes, or
	//                on a second signal.
	requestCtx, stopRequests := newRequestContext(rootCtx)
	defer stopRequests()

	metrics := observability.NewMetrics()
	tracing, err := observability.SetupTracing(rootCtx, cfg.OTelEnabled, cfg.OTelEndpoint, cfg.ServiceName, cfg.OTelInsecure)
	if err != nil {
		log.Warn("tracing disabled", "error", err)
		tracing = &observability.Tracing{}
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tracing.Shutdown(ctx)
	}()

	cacheStore, err := cache.New(cfg, log, metrics)
	if err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	defer func() { _ = cacheStore.Close() }()

	proxyEngine, proxyPool, err := buildProxyEngine(cfg, log, metrics)
	if err != nil {
		return fmt.Errorf("proxy: %w", err)
	}
	defer func() { _ = proxyEngine.Close() }()
	if cfg.ProxyMode != "off" {
		log.Info("proxy layer enabled", "mode", cfg.ProxyMode, "policy", cfg.ProxyPolicy)
	}

	usageStore, err := usage.New(cfg.RedisURL)
	if err != nil {
		return fmt.Errorf("usage store: %w", err)
	}
	defer func() { _ = usageStore.Close() }()

	// Key management is opt-in. Without ADMIN_KEY there is no administrative
	// surface, no Redis read on the auth path and nothing new to defend, which is
	// what a single-tenant deployment wants.
	var (
		keyStore  *security.KeyStore
		adminAuth *security.Authenticator
	)
	if cfg.AdminKey != "" {
		backend, closeBackend, berr := buildKeyBackend(rootCtx, cfg, log)
		if berr != nil {
			return fmt.Errorf("api key store: %w", berr)
		}
		defer closeBackend()
		keyStore = security.NewKeyStore(backend, security.Config{
			Prefix:   cfg.KeyPrefix,
			CacheTTL: cfg.KeyCacheTTL,
			MaxKeys:  cfg.MaxAPIKeys,
		}, log)
		defer func() { _ = keyStore.Close() }()
		adminAuth = security.NewAuthenticator([]string{cfg.AdminKey})
		log.Info("api key management enabled",
			"prefix", cfg.KeyPrefix, "max_keys", cfg.MaxAPIKeys,
			"revocation_latency", cfg.KeyCacheTTL.String(),
			"backend", cfg.KeyStoreBackend)
	}

	rateLimiter, closeLimiter, err := buildRateLimiter(cfg, log, metrics)
	if err != nil {
		return fmt.Errorf("rate limiter: %w", err)
	}
	defer closeLimiter()

	// One tracker per process, shared by every request: the cap is about what this
	// instance is doing, not about what a single request asked for.
	crawlConcurrency := security.NewConcurrency(cfg.KeyCrawlConcurrency)
	if crawlConcurrency.Enabled() {
		log.Info("per-key crawl/map concurrency cap enabled", "limit", cfg.KeyCrawlConcurrency)
	}

	guard := security.NewGuard(cfg.AllowPrivateIPs, 4*time.Second)
	if err := guard.SetAllowlist(cfg.SSRFAllowlist); err != nil {
		return fmt.Errorf("ssrf allowlist: %w", err)
	}
	searcher := search.NewClient(cfg, internalClient(cfg.SearxTimeout, cfg.SearxMaxConns), log, metrics)
	var searcherProxy *search.Client
	if cfg.SearxProxyURL != "" {
		proxyCfg := *cfg
		proxyCfg.SearxURL = cfg.SearxProxyURL
		searcherProxy = search.NewClient(&proxyCfg, internalClient(cfg.SearxTimeout, cfg.SearxMaxConns), log, metrics)
	}
	extractor := extract.NewExtractor(cfg, guard, cacheStore, rootCtx, log, metrics)
	extractor.SetProxyPolicy(proxyEngine, cfg.ProxyMaxRetries, cfg.ProxyFetchExtra)
	defer extractor.Close()
	// Screenshots reuse that browser and that guard, but keep their own timeout
	// and byte cap: a full-page render is slower than a DOM dump, and a picture is
	// bigger than a page of text.
	capturer, closeCapturer := buildScreenshotCapturer(rootCtx, cfg, guard, log)
	defer closeCapturer()
	scorer := buildScorer(cfg, log, metrics)
	chunker := rerank.NewChunker(rerank.ChunkerConfig{
		Tokens: cfg.ChunkTokens, Overlap: cfg.ChunkOverlap, MaxPerPage: cfg.MaxChunksPerPage,
		CharsPerToken: cfg.CharsPerToken, Margin: cfg.TokenSafetyMargin,
	})

	// The local mini-index is off unless INDEX_ENABLED is on: it is an opt-in
	// corpus with a file on disk, not something a search deployment should grow
	// by accident. A corrupt file is logged by index.New and starts empty.
	var localIndex *index.Index
	if cfg.IndexEnabled {
		idx, ierr := index.New(index.Options{Path: cfg.IndexPath, MaxDocs: cfg.IndexMaxPages, Logger: log})
		if ierr != nil {
			return fmt.Errorf("index: %w", ierr)
		}
		// Every seed already saves, so this only covers a document added after the
		// last save; a failure is worth a warning, not a failed shutdown.
		defer func() {
			if cerr := idx.Close(); cerr != nil {
				log.Warn("index not saved on shutdown", "error", cerr)
			}
		}()
		localIndex = idx
		stats := idx.Stats()
		log.Info("local index enabled", "path", stats.Path, "docs", stats.Docs,
			"terms", stats.Terms, "domains", stats.Domains, "max_pages", cfg.IndexMaxPages)
	}

	// The Exa facade's semantic layer is built once per process: one embedder,
	// one index. The store is memory by default and a gob file when
	// VECTOR_STORE=file, so a restart keeps the pages it indexed; either way the
	// index is per replica - see docs/semantic-layer.md - so a sibling that has
	// not fetched a URL answers "not indexed yet" rather than pretending.
	var (
		embedder embed.Embedder
		vectors  vector.Store
	)
	if cfg.SemanticEnabled {
		embedder = semanticEmbedder(cfg, log)
		vectors, err = buildVectorStore(cfg, log)
		if err != nil {
			return fmt.Errorf("semantic vector store: %w", err)
		}
		log.Info("semantic vector store ready",
			"store", cfg.VectorStore, "path", cfg.VectorPath, "docs", vectors.Len())
	}

	var (
		llmClient   *llm.Client
		researchMgr *research.Manager
	)
	// One client serves every model call, so LLM_MAX_CONCURRENCY bounds the
	// structured-extraction fan-out and research together. The client is built
	// whenever a backend is configured, because /extract format=json uses it even
	// with research disabled.
	if cfg.LLMBaseURL != "" {
		client, cerr := llm.New(cfg, log)
		switch {
		case cerr != nil && cfg.ResearchEnabled:
			return fmt.Errorf("llm: %w", cerr)
		case cerr != nil:
			// Research is off and extraction has a local fallback: a broken
			// optional backend degrades the feature instead of stopping the server.
			log.Warn("llm client unavailable; structured extraction stays deterministic", "error", cerr)
		default:
			llmClient = client
			if strings.HasPrefix(cfg.LLMBaseURL, "http://") && !privateLLMHost(cfg.LLMBaseURL) {
				log.Warn("LLM_BASE_URL is plain HTTP to a non-private host; prompts and API keys cross the network unencrypted", "host", cfg.LLMBaseURL)
			}
		}
	}

	// Answers and /crawl instruction filtering keep their research gate: enabling
	// the model for extraction must not silently change /search.
	var answerLLM *llm.Client
	if cfg.ResearchEnabled && llmClient != nil {
		answerLLM = llmClient
		store, serr := research.NewStore(cfg.RedisURL, cfg.ResearchResultTTL)
		if serr != nil {
			return fmt.Errorf("research store: %w", serr)
		}
		tools := &research.LiveTools{Searcher: searcher, Extractor: extractor, Scorer: scorer, Chunker: chunker}
		researchMgr = research.NewManager(cfg, llmClient, tools, store, log)
		// Browsing is optional. The pool is built only when BROWSE_ENABLED is on
		// and BROWSER_URL names a DevTools endpoint; otherwise the manager gets a
		// nil browser and research keeps running on search/extract alone, with a
		// job that asked to browse recording why it could not.
		var (
			browser research.Browser
			bstats  research.BrowseStats
		)
		if pool := buildBrowsePool(cfg, guard, log); pool != nil {
			defer func() { _ = pool.Close() }()
			counters := &browseCounters{}
			counters.register(metrics)
			browser, bstats = pool, counters
			log.Info("browsing enabled",
				"max_sessions", cfg.BrowseMaxSessions, "max_steps", cfg.BrowseMaxSteps,
				"budget", cfg.BrowseBudget.String(), "allowed_hosts", len(cfg.BrowseAllowedHosts))
		} else {
			log.Info("browsing not available: research runs search/extract only",
				"browse_enabled", cfg.BrowseEnabled, "browser_url_set", strings.TrimSpace(cfg.BrowserURL) != "")
		}
		researchMgr.UseBrowser(browser, bstats)
		// The backlog lives in Redis so a restart does not lose queued work and a
		// sibling can adopt it when this replica dies. Without this call the manager
		// falls back to the in-process queue, which is the old single-replica
		// behaviour and is what a test build gets.
		queue, qerr := research.NewReplicaQueue(cfg.RedisURL, replicaID(cfg), cfg.ResearchQueue, log)
		if qerr != nil {
			return fmt.Errorf("research queue: %w", qerr)
		}
		researchMgr.UseQueue(queue)
		researchMgr.Start(context.Background())
		defer researchMgr.Close()
		log.Info("research enabled", "model", cfg.LLMModel, "workers", cfg.ResearchWorkers,
			"queue", "redis", "replica", queue.ID())
	}

	var structuredLLM extract.LLMClient
	if cfg.ExtractLLM && llmClient != nil {
		structuredLLM = llmClient
	}
	deps := api.Deps{
		Config: cfg, Log: log, Metrics: metrics, Cache: cacheStore, Searcher: searcher, SearcherProxy: searcherProxy,
		Structured: extract.NewStructuredExtractor(extract.StructuredConfig{
			Client: structuredLLM, APIKey: cfg.LLMAPIKey,
			Timeout: cfg.ExtractLLMTimeout, Logger: log,
		}),
		Extractor: extractor, Scorer: scorer, Chunker: chunker,
		// Nil unless INDEX_ENABLED is on; index_only then answers an empty 200.
		Indexer:  localIndex,
		Embedder: embedder, Vectors: vectors,
		Auth:        security.NewAuthenticator(cfg.APIKeys),
		AdminAuth:   adminAuth,
		KeyStore:    keyStore,
		Concurrency: crawlConcurrency,
		Limiter:     rateLimiter,
		Proxy:       proxyEngine,
		Screenshot:  capturer,
		Guard:       guard,
		LLM:         answerLLM,
		Usage:       usageStore,
	}
	// A nil *research.Manager stored in the interface is not a nil interface, so
	// the handlers' `research == nil` guard would miss it and panic on Get.
	if researchMgr != nil {
		deps.Research = researchMgr
	}
	srv := api.NewServer(deps)

	httpSrv := &http.Server{
		Addr: cfg.Addr,
		//nolint:staticcheck // h2c is deprecated in favour of http.Server.Protocols, but
		// switching negotiation here needs its own test pass; tracked as follow-up debt.
		Handler:           h2c.NewHandler(srv.Router(), &http2.Server{MaxConcurrentStreams: 250}),
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    1 << 20,
		BaseContext:       func(net.Listener) context.Context { return requestCtx },
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	internal := startInternalServers(cfg, metrics, log)

	errCh := make(chan error, 1)
	go func() {
		ln, lerr := net.Listen("tcp", cfg.Addr)
		if lerr != nil {
			errCh <- lerr
			return
		}
		log.Info("listening", "addr", cfg.Addr, "http2", "h2c")
		if serr := httpSrv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			errCh <- serr
			return
		}
		errCh <- nil
	}()

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go func() {
		for range hup {
			if l, ok := proxyPool.(*proxy.List); ok {
				if err := l.Reload(); err != nil {
					log.Warn("proxy list reload failed", "error", err)
				} else {
					log.Info("proxy list reloaded")
				}
			}
		}
	}()

	select {
	case <-rootCtx.Done():
		log.Info("shutdown signal received, draining",
			"timeout", cfg.ShutdownTimeout.String(), "second_signal", "aborts now")
		// NotifyContext has done its job; listen again so a second signal can abort a
		// drain that is going to miss its deadline anyway. An operator who sends it
		// twice is telling us the wait is over.
		stop()
		forceSignals := make(chan os.Signal, 1)
		signal.Notify(forceSignals, syscall.SIGTERM, syscall.SIGINT)
		defer signal.Stop(forceSignals)
		go func() {
			<-forceSignals
			log.Warn("second shutdown signal, aborting in-flight requests")
			stopRequests()
			_ = httpSrv.Close()
		}()
	case serveErr := <-errCh:
		if serveErr != nil {
			return fmt.Errorf("http server: %w", serveErr)
		}
		return nil
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Warn("graceful shutdown incomplete", "error", err)
		_ = httpSrv.Close()
	}
	// Shutdown waits for handlers; a handler still streaming when the window closes
	// is what this cancels, so the process can exit instead of hanging.
	stopRequests()
	internal.stop(shutdownCtx)
	log.Info("stopped")
	return nil
}

// buildRateLimiter picks where the token bucket lives.
//
// The local bucket is exact, costs nothing and is the right default on one replica.
// On two, each process allows the configured rps on its own, so a caller landing on
// both gets double the limit - which is why "redis" exists and why the choice is
// explicit rather than inferred from the presence of REDIS_URL.
func buildRateLimiter(cfg *config.Config, log *slog.Logger, metrics *observability.Metrics) (security.Limiter, func(), error) {
	if cfg.RateLimitBackend == "redis" {
		limiter, err := security.NewRedisLimiter(cfg.RedisURL, cfg.RateLimitRPS, cfg.RateLimitBurst, log)
		if err != nil {
			return nil, nil, err
		}
		// Fail-open decisions have to be visible: silently allowing traffic because
		// Redis is down is exactly the kind of degradation nobody notices until it
		// matters. The counter lives in the limiter, so it is registered here.
		if metrics != nil {
			if err := metrics.RegisterCounterFunc(
				"tavilyd_rate_limit_fallback_total",
				"Requests allowed because the shared rate limiter could not read Redis.",
				func() float64 { return float64(limiter.Fallbacks()) },
			); err != nil {
				log.Warn("rate limit fallback metric not registered", "error", err)
			}
		}
		log.Info("rate limiting is shared across replicas",
			"backend", "redis", "rps", cfg.RateLimitRPS, "burst", cfg.RateLimitBurst)
		return limiter, func() { _ = limiter.Close() }, nil
	}
	log.Info("rate limiting is per process",
		"backend", "local", "rps", cfg.RateLimitRPS, "burst", cfg.RateLimitBurst,
		"note", "two replicas would allow twice this limit")
	return security.NewRateLimiter(cfg.RateLimitRPS, cfg.RateLimitBurst, 10*time.Minute), func() {}, nil
}

// newRequestContext returns the parent context for every HTTP request.
//
// It carries the signal context's values but not its cancellation, and hands back
// the cancel func the shutdown path uses once the drain window is over. Keeping this
// in one function is what makes the difference testable: a test can cancel the
// signal context and assert that a running request is unaffected.
func newRequestContext(signalCtx context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(context.WithoutCancel(signalCtx))
}

type internalServers struct {
	servers []*http.Server
}

func (i *internalServers) stop(ctx context.Context) {
	var wg sync.WaitGroup
	for _, s := range i.servers {
		wg.Add(1)
		go func(s *http.Server) {
			defer wg.Done()
			if err := s.Shutdown(ctx); err != nil {
				_ = s.Close()
			}
		}(s)
	}
	wg.Wait()
}

// startInternalServers exposes /metrics and /debug/pprof on loopback-only ports.
func startInternalServers(cfg *config.Config, m *observability.Metrics, log *slog.Logger) *internalServers {
	out := &internalServers{}

	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", m.Handler())
	metricsMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	metricsSrv := &http.Server{
		Addr: cfg.MetricsAddr, Handler: metricsMux,
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second,
	}
	out.servers = append(out.servers, metricsSrv)
	go func() {
		log.Info("metrics listening", "addr", cfg.MetricsAddr)
		if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Warn("metrics server stopped", "error", err)
		}
	}()

	if cfg.PprofAddr != "" && cfg.PprofAddr != cfg.MetricsAddr {
		pprofMux := http.NewServeMux()
		pprofMux.HandleFunc("/debug/pprof/", pprof.Index)
		pprofMux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		pprofMux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		pprofMux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		pprofMux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		pprofSrv := &http.Server{
			Addr: cfg.PprofAddr, Handler: pprofMux,
			ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 60 * time.Second, WriteTimeout: 60 * time.Second,
		}
		out.servers = append(out.servers, pprofSrv)
		go func() {
			log.Info("pprof listening", "addr", cfg.PprofAddr)
			if err := pprofSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Warn("pprof server stopped", "error", err)
			}
		}()
	}
	return out
}

// privateLLMHost reports whether an http:// LLM endpoint stays on a private
// address (no warning needed).
func privateLLMHost(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsPrivate() || ip.IsLoopback())
}

// buildProxyEngine constructs the configured pool and policy engine.
func buildProxyEngine(cfg *config.Config, log *slog.Logger, m *observability.Metrics) (*proxy.Engine, proxy.Pool, error) {
	if cfg.ProxyMode == "off" {
		return proxy.NewEngine("off", cfg.ProxyPolicy, nil, nil, cfg.ProxyHostMemoryTTL, m), nil, nil
	}
	var (
		pool proxy.Pool
		err  error
	)
	switch cfg.ProxyMode {
	case "rotating":
		pool, err = proxy.NewRotating(cfg.ProxyEndpoint, cfg.ProxyStickyTemplate, m, cfg.ProxyTLSInsecure)
	case "list":
		pool, err = proxy.NewList(cfg.ProxyListFile, cfg.ProxyStickyTemplate, m, cfg.ProxyTLSInsecure)
	}
	if err != nil {
		return nil, nil, err
	}
	var rules []proxy.Rule
	if cfg.ProxyHostRulesFile != "" {
		data, rerr := os.ReadFile(cfg.ProxyHostRulesFile)
		if rerr != nil {
			_ = pool.Close()
			return nil, nil, rerr
		}
		rules, rerr = proxy.ParseRules(data)
		if rerr != nil {
			_ = pool.Close()
			return nil, nil, rerr
		}
	}
	log.Info("proxy pool ready", "mode", cfg.ProxyMode, "rules", len(rules))
	eng := proxy.NewEngine(cfg.ProxyMode, cfg.ProxyPolicy, pool, rules, cfg.ProxyHostMemoryTTL, m)
	eng.SetMaxConns(cfg.ProxyMaxConnsPerProxy)
	return eng, pool, nil
}

// buildScorer wires the ranking backend.
//
// RERANK_PROVIDER=none builds no TEI client at all: the BM25-only profile (see
// docker-compose.minimal.yml) has no reranker sidecar, and a non-nil client would
// make every rerank pay a failed round-trip to a host that does not exist before
// the fallback ran. "tei" keeps the cross-encoder primary with the same fallback.
func buildScorer(cfg *config.Config, log *slog.Logger, metrics *observability.Metrics) *rerank.Scorer {
	if cfg.RerankProvider == "none" {
		log.Info("ranking is BM25 only: no cross-encoder is dialled",
			"provider", cfg.RerankProvider, "note", "set RERANK_PROVIDER=tei and TEI_URL to rerank")
		return rerank.NewScorer(nil, log, metrics)
	}
	log.Info("ranking uses the cross-encoder with a BM25 fallback",
		"provider", cfg.RerankProvider, "tei_url", cfg.TEIURL, "model", cfg.TEIModel)
	return rerank.NewScorer(rerank.NewTEIClient(cfg, internalClient(cfg.TEITimeout, cfg.TEIParallelism*2)), log, metrics)
}

// buildVectorStore picks the semantic index backend. Memory is the default and
// serves a single replica fine; file keeps the index across a restart, which is
// what a deployment that spends hours indexing pages actually needs. Both
// satisfy vector.Store, so nothing above this choice knows which one it got.
func buildVectorStore(cfg *config.Config, log *slog.Logger) (vector.Store, error) {
	if cfg.VectorStore != "file" {
		return vector.NewMemoryStore(vector.Config{MaxDocs: cfg.SemanticMaxDocs, TTL: cfg.SemanticIndexTTL}), nil
	}
	return vector.NewFileStore(vector.Options{
		Path:    cfg.VectorPath,
		MaxDocs: cfg.SemanticMaxDocs,
		TTL:     cfg.SemanticIndexTTL,
		Log:     log,
	})
}

// semanticEmbedder picks the embeddings backend for the Exa facade's semantic
// layer: an OpenAI-compatible endpoint when one is configured, otherwise the
// offline hash embedder. The fallback is announced loudly, because it ranks by
// word overlap and that is not the same thing as meaning.
func semanticEmbedder(cfg *config.Config, log *slog.Logger) embed.Embedder {
	if cfg.EmbeddingsURL == "" {
		log.Warn("semantic layer enabled with the offline hash embedder: ranking is lexical, set EMBEDDINGS_URL for real embeddings",
			"embedder", "hash-256", "model", cfg.EmbeddingsModel, "weight", cfg.SemanticWeight)
		return embed.NewHashEmbedder()
	}
	log.Info("semantic layer enabled",
		"embedder", "http", "url", cfg.EmbeddingsURL, "model", cfg.EmbeddingsModel,
		"api_key_set", cfg.EmbeddingsAPIKey != "", "weight", cfg.SemanticWeight,
		"index_ttl", cfg.SemanticIndexTTL.String(), "max_docs", cfg.SemanticMaxDocs)
	return embed.NewHTTPEmbedder(cfg.EmbeddingsURL, cfg.EmbeddingsModel, cfg.EmbeddingsAPIKey)
}

// internalClient builds the shared outbound client for trusted services on the
// compose network (no proxy, HTTP/2, pooled connections).
func internalClient(timeout time.Duration, perHost int) *http.Client {
	if perHost <= 0 {
		perHost = 32
	}
	tr := &http.Transport{
		Proxy:                 nil,
		MaxIdleConns:          perHost * 4,
		MaxIdleConnsPerHost:   perHost,
		MaxConnsPerHost:       perHost,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   3 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
		DialContext: (&net.Dialer{
			Timeout:   2 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

// buildBrowsePool builds the browsing runtime's pool, or returns nil when the
// feature is off or BROWSER_URL is not a DevTools endpoint. Nothing is dialled
// here: chromedp connects on the first open, so a browser that is down fails a
// job's browse phase, not startup.
//
// A bad BROWSE_* value is refused by config.Load before this runs; a pool that
// still fails to build (a browser that is not there yet is not one of those)
// degrades to "no browsing" instead of stopping the server.
func buildBrowsePool(cfg *config.Config, guard *security.Guard, log *slog.Logger) *browse.Pool {
	if cfg == nil || !cfg.BrowseEnabled || !usableCDPEndpoint(cfg.BrowserURL) {
		return nil
	}
	caps := browse.CapsFromConfig(cfg)
	pool, err := browse.NewPool(browse.PoolConfig{
		Caps:        caps,
		Guard:       guard,
		MaxSessions: cfg.BrowseMaxSessions,
		NewSession: browse.ChromedpFactory(browse.ChromedpConfig{
			URL:   cfg.BrowserURL,
			Guard: guard,
			Caps:  caps,
			Log:   log,
		}),
		Log: log,
	})
	if err != nil {
		log.Warn("browsing disabled: pool could not be built", "error", err)
		return nil
	}
	return pool
}

// buildScreenshotCapturer attaches POST /screenshot to the browser the extraction
// tier already uses, or returns nil when the feature is off or BROWSER_URL names no
// DevTools endpoint. A nil capturer is not a failure: the endpoint answers 503,
// which is the honest answer for a deployment that runs without a browser.
//
// Nothing is dialled here: chromedp connects on the first capture, so a browser that
// is down fails a request rather than startup.
func buildScreenshotCapturer(parent context.Context, cfg *config.Config, guard *security.Guard, log *slog.Logger) (screenshot.Capturer, func()) {
	if cfg == nil || !cfg.ScreenshotEnabled {
		return nil, func() {}
	}
	if !usableCDPEndpoint(cfg.BrowserURL) {
		// Naming this at startup turns "why does /screenshot answer 503" into a grep
		// hit instead of a guess about the browser container.
		log.Info("screenshots not available: BROWSER_URL is not a devtools endpoint", "browser_url", cfg.BrowserURL)
		return nil, func() {}
	}
	c, err := screenshot.NewChromedp(parent, screenshot.ChromedpConfig{
		URL:      cfg.BrowserURL,
		Timeout:  cfg.ScreenshotTimeout,
		MaxBytes: cfg.ScreenshotMaxBytes,
		Guard:    guard,
		Log:      log,
	})
	if err != nil {
		// SCREENSHOT_* typos are refused by config.Load; what is left is a degraded
		// feature, not a reason to stop the API.
		log.Warn("screenshot disabled: capturer could not be built", "error", err)
		return nil, func() {}
	}
	log.Info("screenshots enabled",
		"timeout", cfg.ScreenshotTimeout.String(), "max_bytes", cfg.ScreenshotMaxBytes,
		"ttl", cfg.ScreenshotTTL.String(), "widths", fmt.Sprintf("%d-%d", screenshot.MinWidth, screenshot.MaxWidth))
	return c, c.Close
}

// usableCDPEndpoint reports whether BROWSER_URL looks like a DevTools endpoint.
// An empty value, or one without a ws/wss/http(s) scheme and a host, is "there is
// no browser here", which is a supported configuration rather than an error.
func usableCDPEndpoint(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	switch u.Scheme {
	case "ws", "wss", "http", "https":
		return true
	default:
		return false
	}
}

// browseCounters are the two unlabelled browsing metrics. They live in the
// process rather than in the engine because "how many browser steps did this
// replica charge" is a fact about the process, and the engine only needs to say
// "one more".
type browseCounters struct {
	steps     atomic.Int64
	fallbacks atomic.Int64
}

func (c *browseCounters) BrowseSteps(n int) {
	if n > 0 {
		c.steps.Add(int64(n))
	}
}

func (c *browseCounters) BrowseFallback() { c.fallbacks.Add(1) }

func (c *browseCounters) register(m *observability.Metrics) {
	_ = m.RegisterCounterFunc("tavilyd_browse_steps_total",
		"Browser actions charged by research browsing sessions.",
		func() float64 { return float64(c.steps.Load()) })
	_ = m.RegisterCounterFunc("tavilyd_browse_fallback_total",
		"Research jobs that asked to browse and produced no browser evidence.",
		func() float64 { return float64(c.fallbacks.Load()) })
}

// replicaID names this process in the shared research queue.
//
// It must survive a restart, or the backlog this replica is holding looks orphaned to
// its siblings. REPLICA_ID wins; otherwise hostname plus the listen address is stable
// per container and unique per process on one host.
func replicaID(cfg *config.Config) string {
	if id := strings.TrimSpace(cfg.ReplicaID); id != "" {
		return id
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "replica"
	}
	return host + "-" + strings.ReplaceAll(cfg.Addr, ":", "_")
}

// buildKeyBackend picks where key records live.
//
// Redis is the default because it is already there and a single-node deployment does
// not need a second database. Postgres is the durable answer: identity that survives
// a cache flush, an instance replacement or a bad FLUSHALL. Both satisfy the same
// KeyBackend interface, so nothing above this function changes.
func buildKeyBackend(ctx context.Context, cfg *config.Config, log *slog.Logger) (security.KeyBackend, func(), error) {
	if cfg.KeyStoreBackend == "postgres" {
		backend, err := security.NewPostgresKeyBackend(ctx, cfg.PostgresURL, log)
		if err != nil {
			return nil, nil, err
		}
		log.Info("api keys are stored in postgres", "table", "api_keys")
		return backend, func() { _ = backend.Close() }, nil
	}
	backend, err := security.NewRedisKeyBackend(cfg.RedisURL)
	if err != nil {
		return nil, nil, err
	}
	log.Info("api keys are stored in redis", "note", "set KEY_STORE=postgres for a durable system of record")
	return backend, func() { _ = backend.Close() }, nil
}
