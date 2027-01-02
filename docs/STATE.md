# tavilyd — current state

Self-hosted Tavily-compatible search/extract/map/crawl/research API in Go, with a
GPU reranker, a proxied fallback path, a Qwen research endpoint, and an
Exa-compatible `/exa/search` + `/exa/contents` facade. This file is the
single-page operational snapshot; README.md is the product documentation.

## Owner and current handoff

| | |
|---|---|
| Author / maintainer | **Aditya Wakharkar** — Tantra AI Labs |
| GitHub | [codewith-aditya](https://github.com/codewith-aditya) |
| LinkedIn | [aditya-wakharkar-29ab10321](https://www.linkedin.com/in/aditya-wakharkar-29ab10321/) |
| License | MIT |
| Public repo | <https://github.com/codewith-aditya/Tavilyd> |
| Private mirror | <https://github.com/codewith-aditya/tavilyd-private> |
| Branch | `release/v1` |
| Public HEAD at handoff | `83a09ff` |
| Private HEAD at handoff | `fbc04f4` |
| Version | `1.3.0` |
| Site | <https://codewith-aditya.github.io/Tavilyd/> |

### Current milestone (2027-01-02)

Completed and verified:

- Tavily-compatible `/search`, `/extract`, `/map`, `/crawl`, `/research`, plus
  the Exa facade (`/exa/search`, `/exa/contents`, `/exa/findSimilar`).
- MCP server with seven tools, including `tavily-search-images` and signed single-use approval for large
  crawls and the `tavily-crawl-confirm` redemption tool.
- Stable snapshot UIDs (`snapshot_uid`, `X-Snapshot-UID`,
  `GET /snapshots/{uid}`), local BM25 `index_only` corpus, semantic file store,
  `POST /screenshot`, PDF extraction, and the two-container BM25 profile.
- `/news` with shared search cache, `session_id` / `X-Session-Id` on
  search/news/images/crawl/map/research, dedicated `POST /images` on SearXNG's
  image engines, and the separate OpenAI-compatible `cmd/chatproxy` with
  `search`/`news`/`crawl` tools and streaming.
- Ranking provenance (`X-Rerank-*`), admin `debug_ranking`, and the BM25-vs-Jina
  quality benchmark (6/10 composite, top-5 64%, nDCG@5 0.755).
- Upgrade tooling: `scripts/upgrade.sh` and `docs/UPGRADING.md`.

Verification at this handoff: `go test ./...` (20 packages), `go vet`,
`golangci-lint` clean, race tests for `internal/api` and `cmd/chatproxy`, Docker
Compose config, and a real end-to-end run against real SearXNG, Redis, Qwen4 and
the local chat proxy (no fake upstream).

Open items / known limits:

- The Jina endpoint used in the quality run has no `/health` (405), so `/health`
  reports the reranker as degraded even though `/rerank` works.
- Provider fallback chains were deliberately not added; discovery remains
  SearXNG plus the local index.
- The Windows 4 GB-VRAM reranker installer is still a design, not code.
- The static status page needs a public `window.ASTRA_API_BASE`; without one the
  GitHub Pages site honestly shows the API as unreachable.
- A chat proxy needs an upstream model that supports OpenAI tool calling; the
  proxy is not a model server.
- `session_id` is grouping/audit metadata, not authentication or a cache key.

## Related repository (reconnaissance only)

| | |
|---|---|
| Upstream | [Role1776/mcp-retrieval](https://github.com/Role1776/mcp-retrieval) |
| Upstream author | **Role1776** (MIT, copyright 2026) |
| What it is | Go MCP server exposing `web_search`, `web_search_images`, `web_scrape`; DuckDuckGo Lite + Bing Images + readability, no API keys, stdio/HTTP |
| Local clone | `F:/tmp/mcp-retrieval` — clean upstream clone, no local commits |
| Attribution rule | Keep the upstream MIT copyright; if forked, add "Fork maintained by Aditya Wakharkar / Tantra AI Labs" rather than replacing the original author |

## Architecture and services

```
client (Tavily SDK / LangChain / LlamaIndex / curl)
  │  POST /search /extract /map /crawl /research, SSE
  ▼
api (Go, distroless, :8080 published)
  ├── searxng        direct discovery, engines: bing, duckduckgo, brave, mojeek, startpage, yahoo
  ├── searxng-proxy  second SearXNG instance used only when direct discovery fails/empties
  ├── redis          cache (LRU in api + Redis L2), research jobs, usage counters, feedback
  ├── browser        chromedp/headless-shell :9222, via proxyrelay when proxying
  ├── proxyrelay     internal CONNECT relay for Chrome, policy engine, SSRF-checked
  └── reranker       tavilyd-reranker (PyTorch + bge-reranker-v2-m3 FP16, CUDA via CDI)
```

| service | image / build | port | notes |
|---|---|---|---|
| api | Dockerfile (Go static → distroless nonroot) | 8080 | only published port; read-only rootfs, cap_drop ALL |
| searxng | searxng/searxng:2026.11.21-c6ee3e9fd | internal 8080 | JSON API, limiter off; google disabled (6 s p95) |
| searxng-proxy | same image, PROXY_SEARXNG=on | internal 8080 | fallback discovery through the proxy |
| redis | redis:7.2.17-alpine | internal 6379 | maxmemory 4gb, allkeys-lru, AOF |
| browser | chromedp/headless-shell:159.0.8154.13 | internal 9222 | shm 4g; images/fonts/media/trackers blocked at CDP |
| proxyrelay | Dockerfile.relay (Go static) | internal 8888 | no auth, compose network only |
| reranker | reranker-gpu/ (torch 2.1.2+cu121) | internal 80 | TEI-compatible /rerank, FP16, sm_61 |

Exa facade: `/exa/search` maps Exa fields onto the same pipeline (`type`: lite→fast,
auto→basic, deep→advanced; `numResults` capped at 20) and returns Exa's envelope;
`/exa/contents` maps `ids` onto the extractor. Both accept `x-api-key`, return
`costDollars.total=0`, and use an 8 s deadline (Tavily keeps 6 s) so per-result
image extraction can finish.

Semantic layer (P1): pages fetched by `/extract` or `/exa/contents` are embedded
(hash embedder unless `EMBEDDINGS_URL` is set) into a per-replica index that is
in memory by default or a gob snapshot when `VECTOR_STORE=file` (`VECTOR_PATH`);
`type`: neural|auto|deep blends cosine against the lexical score with
`SEMANTIC_WEIGHT` and reports `resolvedSearchType`; `/exa/findSimilar` returns
neighbours of an indexed URL or query and answers 404 for a URL that was never
fetched. `/search` ranking is unchanged. The index stays per replica even with a
file: one file per process, no shared volume. See docs/semantic-layer.md.

Data flow for `/search`: auth → rate limit → cache (LRU/Redis, single-flight) →
SearXNG discovery (direct, fallback proxy instance) → hedged tier-1 extraction
(HTTP+uTLS; failed pages fall back to their snippet) → chunk + rerank (TEI, or
BM25 for `fast`) → floor + backfill (pool 2x max_results) → response.

## Current production configuration

| setting | value |
|---|---|
| `SNIPPET_FALLBACK` | `true` |
| `MIN_RESULT_SCORE` | `0.10` |
| `MIN_RELATIVE_SCORE` | `0.05` |
| `SNIPPET_MIN_RELATIVE_SCORE` | `0.02` |
| candidate pool | `2 × max_results` (backfill uses the unused half) |
| `FETCH_BASIC_TIMEOUT` / `_FETCH_CONCURRENCY` | `400ms` / `16` |
| `SEARXNG_TIMEOUT` | `2200ms` |
| proxy | `PROXY_MODE=rotating`, `PROXY_POLICY=direct_first`, `PROXY_TLS_INSECURE=true` |
| SearXNG primary | `SEARXNG_URL=http://searxng-proxy:8080` (proxied discovery) |
| SearXNG fallback | `SEARXNG_PROXY_URL=http://searxng:8080` (direct instance) |
| SearXNG proxying | `PROXY_SEARXNG=on` for the proxy instance |
| engines | bing, duckduckgo, yahoo (2 per query, round-robin, 2 min cooldown); google disabled, brave removed (IP blocked) |
| research | `LLM_BASE_URL=<private inference endpoint>`, model `nvidia/nemotron-3.5-lightning`, `LLM_THINKING=off`, create status 200 |

## Environment variables

Parsed and validated at startup into one typed struct; invalid values abort
startup. Defaults from `internal/config/config.go` plus compose-only vars.

| variable | default |
|---|---|
| `ALLOW_PRIVATE_IPS` | `false` |
| `API_KEY` | `nil` |
| `BROWSER_BREAKER_INTERVAL` | `30*s` |
| `BROWSER_BREAKER_MAX_REQUESTS` | `2` |
| `BROWSER_BREAKER_TIMEOUT` | `15*s` |
| `BROWSER_IDLE_TIMEOUT` | `3*s` |
| `BROWSER_MAX_TABS` | `8` |
| `BROWSER_URL` | `"ws://browser:9222"` |
| `CACHE_TTL` | `15*m` |
| `CACHE_VERSION` | `"6"` |
| `CHATPROXY_ADDR` | `":8091"` |
| `CHATPROXY_AUTH_KEYS` | `""` (comma-separated gateway keys) |
| `CHATPROXY_MAX_ROUNDS` | `4` |
| `CHATPROXY_PUBLISH_PORT` | `8091` (compose) |
| `CHATPROXY_TIMEOUT` | `120s` |
| `CHATPROXY_TOOL_TIMEOUT` | `60s` |
| `CHARS_PER_TOKEN` | `4.0` |
| `CHUNK_OVERLAP` | `50` |
| `CHUNK_TOKENS` | `350` |
| `CLEAN_CTA_PHRASES_FILE` | `""` |
| `CLEAN_ENABLED` | `true` |
| `CLEAN_LINK_DENSITY` | `0.5` |
| `CLEAN_MAX_TOKEN_CHARS` | `2000` |
| `CLEAN_MIN_ALPHA` | `0.4` |
| `EMBEDDINGS_API_KEY` | `""` (bearer for `EMBEDDINGS_URL`) |
| `EMBEDDINGS_MODEL` | `"text-embedding-3-small"` |
| `EMBEDDINGS_URL` | `""` (empty = offline hash embedder) |
| `EXTRACT_CACHE_TTL` | `24*h` |
| `EXTRACT_LLM` | `true` (model shapes /extract format=json when LLM_BASE_URL and LLM_API_KEY are set) |
| `EXTRACT_LLM_TIMEOUT` | `20*s` (one model call, within [1s,60s]) |
| `FETCH_ADVANCED_TIMEOUT` | `4*s` |
| `FETCH_BASIC_TIMEOUT` | `2*s` |
| `FETCH_CONCURRENCY` | `12` |
| `FETCH_MAX_BYTES` | `5<<20` |
| `FETCH_TOTAL_TIMEOUT` | `5*s` |
| `FETCH_USER_AGENT` | `Chrome UA constant` |
| `HTTP_ADDR` | `":8080"` |
| `HTTP_IDLE_TIMEOUT` | `120*s` |
| `HTTP_MAX_BODY_BYTES` | `1<<20` |
| `HTTP_READ_HEADER_TIMEOUT` | `5*s` |
| `HTTP_READ_TIMEOUT` | `10*s` |
| `HTTP_SHUTDOWN_TIMEOUT` | `20*s` (SIGTERM drain window; second signal aborts now) |
| `HTTP_WRITE_TIMEOUT` | `30*s` |
| `LLM_API_KEY` | `""` |
| `LLM_BASE_URL` | `""` |
| `LLM_CA_FILE` | `""` |
| `LLM_CONTEXT_TOKENS` | `32768` |
| `LLM_CONNECT_TIMEOUT` | `5s` |
| `LLM_HEALTH_TIMEOUT` | `5s` |
| `LLM_ANSWER_TIMEOUT` | `1.5s` |
| `SEARCH_ENGINES` | `bing,duckduckgo,yahoo` |
| `SEARCH_ENGINES_PER_QUERY` | `2` |
| `SEARCH_ENGINE_COOLDOWN` | `2m` |
| `LLM_MAX_CONCURRENCY` | `2` |
| `LLM_MAX_OUTPUT_TOKENS` | `2048` |
| `LLM_MODEL` | `"Qwen3.8-27B-FP8"` |
| `LLM_THINKING` | `"auto"` |
| `LLM_TIMEOUT` | `180*s` |
| `LOG_LEVEL` | `slog.LevelInfo` |
| `INDEX_ENABLED` | `false` (on/off; on requires `INDEX_PATH`, see [index.md](index.md)) |
| `INDEX_MAX_PAGES` | `50000` (100..1000000, oldest fetch evicted first) |
| `INDEX_PATH` | `""` (gob file, created on the first seed) |
| `LRU_ENTRIES` | `2000` |
| `MAX_CHUNKS_PER_PAGE` | `24` |
| `MAX_CHUNKS_TOTAL` | `200` |
| `MAX_REDIRECTS` | `5` |
| `METRICS_ADDR` | `"127.0.0.1:9090"` |
| `MIN_RELATIVE_SCORE` | `0.05` |
| `MIN_RESULT_SCORE` | `0.10` |
| `NEGATIVE_CACHE_TTL` | `5*m` |
| `OTEL_ENABLED` | `false` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `""` |
| `INJECTION_BLOCK` | `false` |
| `INJECTION_SCAN` | `true` |
| `PDF_ENABLED` | `on` |
| `PDF_MAX_BYTES` | `20M` (1M-100M) |
| `PDF_MAX_PAGES` | `200` (0 = all, parser stops at 5000) |
| `PII_BLOCK` | `true` |
| `SCREENSHOT_ENABLED` | `on` |
| `SCREENSHOT_MAX_BYTES` | `8M` |
| `SCREENSHOT_TIMEOUT` | `20s` |
| `SCREENSHOT_TTL` | `10m` |
| `SNAPSHOT_TTL` | `720h` |
| `OTEL_EXPORTER_OTLP_INSECURE` | `true` |
| `PPROF_ADDR` | `"127.0.0.1:6060"` |
| `PROXY_CONNECT_TIMEOUT` | `2*s` |
| `PROXY_ENDPOINT` | `""` |
| `PROXY_FETCH_TIMEOUT_EXTRA` | `s` |
| `PROXY_HOST_MEMORY_TTL` | `h` |
| `PROXY_HOST_RULES` | `""` |
| `PROXY_LIST_FILE` | `""` |
| `PROXY_MAX_CONNS_PER_PROXY` | `64` |
| `PROXY_MAX_RETRIES` | `1` |
| `PROXY_MODE` | `"off"` |
| `PROXY_POLICY` | `"direct_first"` |
| `PROXY_SEARXNG` | `false` |
| `PROXY_STICKY_TEMPLATE` | `""` |
| `PROXY_TLS_INSECURE` | `false` |
| `CREDIT_LIMIT` | `0` (unlimited; 402 when exceeded) |
| `CREDIT_LIMIT_PERIOD` | `all` or `month` (month needs `CREDIT_LIMIT_MONTHLY`) |
| `CREDIT_LIMIT_MONTHLY` | `0` (cap used when `CREDIT_LIMIT_PERIOD=month`) |
| `IDEMPOTENCY_TTL` | `24h` (replay window for `Idempotency-Key`; 0 disables) |
| `KEY_CRAWL_CONCURRENCY` | `2` (simultaneous crawl+map per key; 0 disables, per process) |
| `RATE_LIMIT_BACKEND` | `local` (`redis` = one shared bucket for the deployment) |
| `RATE_LIMIT_BURST` | `20` |
| `RATE_LIMIT_RPS` | `10` |
| `RAW_CONTENT_MAX_CHARS` | `60000` |
| `REDIS_TIMEOUT` | `250*ms` |
| `REDIS_URL` | `"redis://redis:6379/0"` |
| `REQUEST_DEADLINE` | `6*s` |
| `RESEARCH_CREATE_STATUS` | `200` |
| `RESEARCH_DEADLINE_MINI` | `90*s` |
| `RESEARCH_DEADLINE_PRO` | `300*s` |
| `RESEARCH_SYNTHESIS_TIMEOUT` | `180*s` |
| `RESEARCH_ENABLED` | `set when LLM_BASE_URL is set` |
| `RESEARCH_JOB_TTL` | `30*m` |
| `RESEARCH_MAX_JOBS` | `500` (maximum `100000`; 0 disables the cap) |
| `RESEARCH_MAX_JOBS_PER_KEY` | `2` |
| `RESEARCH_MAX_LLM_CALLS_MINI` | `12` |
| `RESEARCH_MAX_LLM_CALLS_PRO` | `40` |
| `RESEARCH_MAX_PAGES_MINI` | `8` |
| `RESEARCH_MAX_PAGES_PRO` | `20` |
| `RESEARCH_MAX_TOKENS_MINI` | `40000` |
| `RESEARCH_MAX_TOKENS_PRO` | `120000` |
| `KEY_STORE` | `redis` (or `postgres` for a durable system of record) |
| `POSTGRES_URL` | `""` (required when `KEY_STORE=postgres`) |
| `REPLICA_ID` | `derived from hostname + addr` (must be stable across restarts) |
| `RESEARCH_QUEUE` | `16` (backlog cap **per replica**) |
| `RESEARCH_RESULT_TTL` | `24*h` |
| `RESEARCH_WORKERS` | `2` |
| `SEARXNG_BREAKER_INTERVAL` | `30*s` |
| `SEARXNG_BREAKER_MAX_REQUESTS` | `3` |
| `SEARXNG_BREAKER_TIMEOUT` | `10*s` |
| `SEARXNG_CANDIDATE_PAD` | `8` |
| `SEARXNG_MAX_CONNS` | `64` |
| `SEARXNG_PROXY_URL` | `""` |
| `SEARXNG_TIMEOUT` | `2500*ms` |
| `SEARXNG_URL` | `"http://searxng:8080"` |
| `SEMANTIC_ENABLED` | `true` |
| `SEMANTIC_INDEX_TTL` | `24*h` |
| `SEMANTIC_MAX_DOCS` | `5000` |
| `SEMANTIC_WEIGHT` | `0.35` |
| `SERVICE_NAME` | `"tavilyd"` |
| `SNIPPET_FALLBACK` | `true` |
| `SNIPPET_MAX_CHARS` | `1500` |
| `SNIPPET_MAX_CHARS_ADVANCED` | `3000` |
| `SNIPPET_MIN_RELATIVE_SCORE` | `0.02` |
| `SSRF_ALLOWLIST` | `nil` |
| `TEI_BREAKER_INTERVAL` | `30*s` |
| `TEI_BREAKER_MAX_REQUESTS` | `5` |
| `TEI_BREAKER_TIMEOUT` | `10*s` |
| `TEI_MAX_BATCH` | `32` |
| `TEI_MODEL` | `"BAAI/bge-reranker-v2-m3"` |
| `TEI_PARALLELISM` | `4` |
| `TEI_TIMEOUT` | `1500*ms` |
| `TEI_URL` | `"http://reranker:80"` |
| `TOKEN_SAFETY_MARGIN` | `1.15` |
| `UPSTREAM_API_KEY` | `""` (chat proxy; server-side only) |
| `UPSTREAM_BASE_URL` | required by `cmd/chatproxy` (OpenAI-compatible `/v1`) |
| `UPSTREAM_MODEL` | required by `cmd/chatproxy` |
| `VECTOR_PATH` | `""` (required when `VECTOR_STORE=file`) |
| `VECTOR_STORE` | `memory` (or `file`) |
| `HF_TOKEN` | `(empty)` |
| `JUDGE_TMPL` | `scripts/judge_relevance.tmpl` |
| `MCP_API_KEY` | `uses API_KEY when set` |
| `MCP_API_URL` | `http://127.0.0.1:8080` |
| `PROXY_SEARXNG_SCHEME` | `http` |
| `PUBLISH_PORT` | `8080` |
| `RERANK_BATCH_SIZE` | `16 (compose)` |
| `RERANK_DTYPE` | `fp16 (compose)` |
| `RERANK_MAX_LENGTH` | `512 (compose)` |
| `RERANK_PROVIDER` | `tei` (or `none` for BM25-only ranking) |
| `SEARXNG_SECRET` | `required by compose (openssl rand -hex 32)` |
| `TAVILYD_VERSION` | `1.3.0` |
| `TAVILY_API_KEY` | `(unset; eval comparison only)` |

## Key management (managed keys)

- Off by default. `ADMIN_KEY` (16+ chars) plus `REDIS_URL` mounts `POST /keys`,
  `GET /keys` and `DELETE /keys/{id}`; without it the routes 404.
- Records live in one Redis hash (`apikeys:v1`), addressed by the first 16 hex
  characters of the SHA-256 of the token. The secret is never stored, so the
  plaintext exists only in the `201` response.
- Auth accepts an `API_KEY` bootstrap key or a managed key. Env keys are checked
  first because they cost no Redis read; both end up with the same identity.
- A loaded snapshot is trusted for `KEY_CACHE_TTL` (default `30s`), which is the
  worst-case revocation delay on a replica that did not perform the revoke. A
  create or revoke refreshes the local snapshot immediately.
- **Authentication reads the cache; administration does not.** `Create`, `List`
  and `Revoke` reload from Redis before acting, because a replica whose snapshot
  predates a create would otherwise answer `404` for a key that exists (measured
  against a real Redis: issue on A, revoke on B within the TTL). If that reload
  fails they answer `503` rather than acting on stale data - a revoke that reports
  success while storage still holds a live key is worse than an error.
- `last_seen` is stored in `apikeys:v1:seen`, not inside the record, so a
  background write cannot rewrite (and thereby undo) a revocation. Verified
  end-to-end: revoke on B, use the key on A inside its TTL, record still revoked.
- `MAX_API_KEYS` (default `500`) caps stored records, revoked ones included; a
  full store answers `409`, an unreachable store answers `503`, an unknown or
  wrong admin credential answers `401`.
- `ADMIN_KEY` is not a customer key: `Server.authenticate` only checks the
  customer authenticator and the key store, so an admin secret on `/search` is a
  `401`.

## Local development without Docker (Windows)

The compose file runs Redis in a container; on a workstation the portable Windows
build works the same way and is what the key store was verified against.

```bash
# once: grab the msys2 build from github.com/redis-windows/redis-windows
gh release download 8.12.2 -R redis-windows/redis-windows \
  -p 'Redis-8.12.2-Windows-x64-msys2.zip'
unzip Redis-8.12.2-Windows-x64-msys2.zip -d /f/tools/redis

# every time: loopback only, config in F:/tools/redis/redis-dev.conf
cd /f/tools/redis && ./redis-server.exe redis-dev.conf
./redis-cli.exe ping                       # PONG

# and point the API at it
REDIS_URL=redis://127.0.0.1:6379/0 \
ADMIN_KEY=$(openssl rand -hex 16) \
  go run ./cmd/server
```

`redis-cli.exe HGETALL apikeys:v1` is the quickest way to see what the store
actually persisted; `apikeys:v1:seen` holds the timestamps separately.

`scripts/e2e_keys_redis.sh` drives two replicas against that Redis and asserts the
30-odd properties a single unit test cannot reach (cross-replica revoke, the
revocation window, the last_seen/no-resurrection rule, the no-replay rule). It is
what found the two multi-replica bugs fixed in this pass, so run it after touching
the store:

```bash
REDIS_CLI=/f/tools/redis/redis-cli.exe bash scripts/e2e_keys_redis.sh
```


## Shutdown

- Two lifetimes, deliberately separate: `rootCtx` (background components) is
  cancelled by SIGTERM, while `requestCtx` - the parent of every HTTP request - is
  **not**. It used to be, which meant the signal aborted in-flight work before
  `http.Server.Shutdown` could drain it: every restart ended a few searches and
  crawls mid-response.
- Drain sequence: SIGTERM -> stop accepting -> wait up to `HTTP_SHUTDOWN_TIMEOUT`
  for handlers -> cancel `requestCtx` (ends streams that outlived the window) ->
  close internal servers -> exit.
- A second SIGTERM/SIGINT cancels `requestCtx` and closes connections immediately.
- Covered by `cmd/server/main_test.go`, including a control case that fails if the
  request context is ever wired back to the signal context.

## Rate limiting

- `RATE_LIMIT_BACKEND=local` (default) keeps a token bucket per process:
  `x/time/rate`, burst `RATE_LIMIT_BURST`, refill `RATE_LIMIT_RPS`, idle buckets
  pruned every half TTL.
- `RATE_LIMIT_BACKEND=redis` puts the same bucket in Redis
  (`internal/security/redislimit.go`, one Lua script, one hash per caller named
  `rl:v1:<8-byte hash>` so peer addresses never appear in the keyspace). Needed as
  soon as there is more than one replica: per-process buckets multiply the limit.
- A managed key can carry `rate_limit_rps`/`rate_limit_burst` (see `KeyRateLimit` in
  `internal/security/keystore.go`). Both limiters implement `BudgetedLimiter`, and
  `RateLimitMiddleware` reads the override from the request context, where
  `APIKeyContextMiddleware` put it from the record it already authenticated - so a
  key with a budget of its own is limited even when `RATE_LIMIT_RPS=0`.
- The shared limiter **fails open**: a Redis error allows the request, increments
  `fallbacks` (also exported as `tavilyd_rate_limit_fallback_total`), logs at most
  once per 30s, and starts a 5s cooldown during which Redis is not contacted at all.
- Latency is bounded, measured, not assumed: `MaxRetries=0`, `DialTimeout` 50ms, and
  a **120ms context deadline around each `EVAL`**. Without that deadline the client's
  own pool-level dial retry loop cost 1.7s per failed call; cancelling the context
  ends it. Measured against a dead port: 126ms for the first call after a cooldown,
  3ms for the rest.
- Buckets expire after their refill window plus a minute, so Redis does not grow a
  key per credential that ever connected.
- Integration tests run when `TAVILYD_TEST_REDIS_URL` is set and skip otherwise, so
  `go test ./...` stays offline:
  `TAVILYD_TEST_REDIS_URL=redis://127.0.0.1:6379/9 go test ./internal/security/ -run RedisLimiter`.

## Concurrency (crawl and map)

- `KEY_CRAWL_CONCURRENCY` (default `2`) caps simultaneous `/crawl` + `/map` requests
  per caller in `security.Concurrency`. Over the cap: `429` with `Retry-After`,
  `X-Concurrency-Limit` and `X-Concurrency-In-Use`.
- The middleware wraps exactly those two routes inside the router, so no other
  endpoint pays for the bookkeeping.
- Identity is `rateLimitKey`: the verified key, else the peer address. A caller
  cannot escape the cap by dropping its credential.
- The counter is per process (`N` replicas = `N x limit`) and forgets a caller the
  moment its last request finishes, so the map size follows active work, not the
  number of credentials that ever connected.
- The extractor's fetch pool (`FETCH_CONCURRENCY`) is still created per call, so the
  cap limits *requests*, not the total sockets one request may open. That is the next
  step if a single crawl ever needs bounding.

## Local race detection (Windows)

`go test -race` needs cgo, and this workstation has no gcc on `PATH` by default - so a
data race is invisible locally while CI (Linux) catches it. The toolchain is installed;
point the shell at it once per session:

```bash
export PATH="$PATH:$LOCALAPPDATA/Microsoft/WinGet/Links"   # mingw-w64 (WinLibs)
CGO_ENABLED=1 CC=gcc go test -race ./internal/research/ ./internal/security/
```

MSVC (`vcvars64.bat`) does **not** work: Go's cgo needs a gcc-compatible driver, not
`cl.exe`. With mingw in place the whole suite runs under the detector in about the
same time as without it.

## Key storage backend

- `internal/security/pgstore.go` implements the existing `KeyBackend` interface over
  one table, `api_keys` (`id text primary key, label, created_at, last_seen, revoked,
  revoked_at, credit_limit, rate_limit_rps, rate_limit_burst`), plus a partial index
  on live rows.
- The schema is applied on startup and must stay idempotent: `CREATE TABLE IF NOT
  EXISTS` for a new database, plus `ALTER TABLE ... ADD COLUMN IF NOT EXISTS` for the
  two per-key rate limit columns, which an older table does not have. No migration
  tool yet, because no column has *changed* shape.
- `TouchSeen` is a single-column `UPDATE`. It must never be "simplified" into a full
  upsert: that is the write that can clear a revocation.
- Timestamps are truncated to **microseconds** in `KeyStore` (`nowStamp`), because
  `timestamptz` keeps microseconds and a record that changes when read back makes an
  idempotent revoke answer differently on the second call. Found by the round-trip
  test, not by reading the code.
- A failure to reach Postgres at startup is fatal: handing out keys it cannot persist
  is worse than refusing to start.
- Verified live: a key issued through `POST /keys` landed as a row, survived
  `FLUSHALL` on Redis (still `200` on `/usage`), and `DELETE /keys/{id}` flipped
  `revoked` in the table and the key started returning `401`.

## Research refusals

- Two refusals share the 429 but not the meaning: `key_limit` (this credential has its
  jobs running) and `queue_full` (the backlog is full). They are different types
  (`research.BusyError` with a `Kind`), different messages, different `Retry-After`
  (10s vs 2s), and they set `X-Research-Reason`.
- `tavilyd_research_rejected_total{reason}` counts them separately, which is how an
  operator tells a noisy customer from an undersized queue.
- `errors.Is(err, research.ErrBusy)` still matches both, so older callers keep working.
- A storage outage is a 503 and must not be counted as a refusal.

## Research queue

- The backlog is Redis, not a channel: `research:q:v1:<replica>` (waiting ids),
  `research:proc:v1:<replica>` (ids a worker owns), `research:alive:v1:<replica>`
  (liveness, TTL 15s refreshed every 5s).
- `Pop` is a single `BLMOVE` from backlog to processing list, so an id is always in
  exactly one of them: a worker that dies mid-run leaves the job recoverable instead
  of stranded in `in_progress`.
- A supervisor on every replica reclaims, every 10s, the backlog *and* the processing
  list of any replica whose liveness key expired. `LMOVE` is atomic per id, so two
  supervisors cannot duplicate a job.
- Execution is sticky to the replica that accepted the request while it is alive: the
  SSE subscriber lives there. After failover, streaming is gone with its replica and
  `GET /research/{id}` is the way to get the result.
- `REPLICA_ID` must be stable across restarts (default: hostname + listen address);
  a new id orphans the backlog the process was holding.
- `Close` deletes the liveness key before exiting, so a graceful shutdown hands the
  backlog over immediately instead of waiting out the TTL.

## Research job state and locking

- One `*Job` per request is written by the worker that owns it and read by
  `GET /research/{id}`, the SSE handler and the eviction sweeper. All three read
  under `Manager.mu` and get a **deep copy** (`Job.Clone`: sources slice, raw JSON
  buffer and file list duplicated), so a reader never holds memory the worker is
  still writing.
- The engine does not touch the shared object directly: `Engine.RunWith` reports
  every mutation through a `JobWriter`, which `Manager.run` binds to the same mutex.
  `Engine.Run` still exists for single-owner callers (tests) and writes directly.
- The store write after a job finishes uses a snapshot taken under the lock, so
  marshal never races with a reader.
- History: before this, `Get` copied the struct after unlocking and the engine wrote
  fields on its own goroutine. It was invisible in CI because the race window is a
  few instructions wide, and unprovable on Windows where there is no gcc for
  `-race`; the Linux CI job is what checks it.

## Research job retention

- **Heap and Redis retain separately.** `RESEARCH_JOB_TTL` (default `30m`) evicts a
  finished job from the in-process map; `RESEARCH_RESULT_TTL` (default `24h`)
  expires the Redis copy. Expiring Redis frees no heap, so before the map was
  bounded a research-enabled deployment leaked one `Job` - full report text
  included - per request until the process restarted.
- **Only terminal jobs go.** Completed/failed/cancelled ones are evicted; a queued
  or running job stays whatever its age. `RESEARCH_MAX_JOBS` (default `500`) is the
  backstop: past the cap the oldest finished jobs are dropped. `0` disables either
  setting on its own, a non-zero `RESEARCH_JOB_TTL` below `1m` fails startup, and
  `RESEARCH_MAX_JOBS` above `100000` is rejected as a typo.
- **The sweeper** runs every `RESEARCH_JOB_TTL/4` clamped to `[10s, 1m]` (`30s` when
  eviction is disabled) and logs one line per sweep that removed something, so a
  quiet log means nothing was evicted, not that the sweeper stopped.

## Usage accounting (per key)

- `GET /usage` returns `requests, searches, extracts, maps, crawls, research,
  credits, tokens_in, tokens_out, last_used` plus the key's `rate_limit`
  (`rps/burst/rpm`). `?period=month` (or `YYYY-MM`) reads the calendar-month
  bucket instead of the lifetime one and adds `period_start`/`period_end`,
  `quota_period` and `quota_period_label`.
- Counters are written to the lifetime hash **and** the month hash in one
  pipeline, so a new month starts at zero with no reset job.
- Counters are stored in Redis under a SHA-256 hash of the key (plaintext keys
  are never used in Redis keys).
- Credits are charged on every request, not only when `include_usage` is set.
- Tokens are estimated at 4 chars/token; they are accounting metadata, not
  tokenizer-exact.
- Rate limit: token bucket per **verified** key, default 10 rps / burst 20
  (600 RPM); 429 + `Retry-After` on exhaustion. An unverified or rotated
  `Authorization` header shares one bucket per peer address.
- Quota window: `CREDIT_LIMIT_PERIOD=all` (default) enforces the lifetime
  `CREDIT_LIMIT`; `=month` enforces `CREDIT_LIMIT_MONTHLY` against the current
  month. Both answer 402 through `enforceQuota`.
- `Idempotency-Key` on any POST replays the stored response for
  `IDEMPOTENCY_TTL` (24 h) per caller, so a retry cannot create a second job or
  charge twice.

## Health model (after the probe fix)

- Core dependencies: `redis`, `searxng`, `reranker`, `browser`. `overall=down`
  if any is down; `degraded` if a core probe succeeds but is slow (redis >250 ms,
  network deps >2 s); otherwise `ok`.
- Optional dependencies: `llm`, `proxy`, individual engines. They are listed
  under `optional` and their names under `optional_degraded`; they never flip an
  otherwise healthy service. A suspended engine appears as `engine:<name>`.
- LLM probe: background loop every 30 s, `LLM_HEALTH_TIMEOUT` (5 s), connect
  timeout 5 s, one jittered retry. The snapshot is cached and `/health` never
  probes the LLM. Only 3 consecutive failures set the optional LLM to degraded.
- `include_answer` uses `LLM_ANSWER_TIMEOUT` (1.5 s); on timeout the response is
  still 200 with `answer: null` and `X-Answer-Status: unavailable`.

## Benchmarks (measured, not estimates)

**Cold `basic` with max_results=10, 30 distinct queries (`X-Timing` stages, ms):**

| run | total p50/p95 | search | tier1 sum | tier2 | rerank |
|---|---|---|---|---|---|
| before tuning (proxied discovery) | 2358 / 4325 | 586 / 1303 | 3831 / 15742 | 0 | 447 / 816 |
| direct engines + 600 ms page budget | 1642 / 2270 | 673 / 770 | 1613 / 4488 | 0 | 362 / 476 |
| **relevance-first (current)** | **2503 / 6003** | 673 | 1613 | 0 | 362 |

**Depth targets (20 queries):** `ultra-fast` p50 119 / p95 654 (target met);
`fast` p50 1783 / p95 2348 (target 1.2 s missed); warm cache hit 0.6–1 ms.
Current config trades latency for relevance: basic 2.5 s vs the 1.8 s target.

**60-query quality eval (Qwen judge 0/1/2, `scripts/judge_relevance.tmpl`):**

| config | precision@3 | precision@5 | junk top-1 | avg results | p50 | p95 |
|---|---|---|---|---|---|---|
| old (no snippet fallback, floor 0.10/0.05) | 0.82 | 0.74 | 13% | 4.9 | 2927 | 6007 |
| floor=0 | 0.82 | 0.70 | 12% | 8.3 | 2383 | 6005 |
| **new (snippet TEI + fallback + floors + 2x pool)** | **0.92** | **0.89** | **7%** | 7.1 | 2540 | 3854 |

The first "new" run had `SNIPPET_FALLBACK` silently unwired (field existed but the
loader never read the env var, so it behaved like old with 2x pool: P@5 0.77).
After fixing the loader the same 60 queries scored P@5 0.89 / P@3 0.92, junk 7%,
avg 7.1 results. **Extended eval — 100 queries (60 + 40 new) × 3 cold runs per config:**

| config | P@3 mean (spread) | P@5 mean (spread) | junk top-5 | avg results | p50 |
|---|---|---|---|---|---|
| old | 0.884 (0.041) | 0.758 (0.115) | 24.2% | 5.0 | 3170 |
| floor=0 | **0.988 (0.004)** | **0.969 (0.007)** | **3.1%** | 8.5 | **2019** |
| new (floors 0.10/0.05) | 0.943 (0.041) | 0.902 (0.072) | 9.8% | 6.9 | 2692 |

This reverses the earlier 60-query finding: once snippet fallback is wired and
snippets are cross-encoded, **floor=0 is the quality winner** (P@5 0.969, junk
3.1%, p50 2019 ms) and the floor is what creates backfill junk. Production was
returned to the user-requested floors (0.10/0.05/0.02) after the eval; switching
to floor=0 is a one-env change pending a product decision. Worst-20 lists are in
`bench/quality/extended-*.json` (`worst20`).

**Proxy handshake (20 curl samples):** DNS 2 ms, TCP connect 10 ms, **TLS to
proxy 1.0–5.9 s (median ~1.5 s)**, TTFB ~2.1 s; connection reuse drops a repeat
to 0.6 s. This, not a degraded endpoint, was the proxied-discovery floor.

**Engines (300 diverse queries, direct):** bing 19.4 results/query, p50 628;
duckduckgo 19.1, 620; brave 19.2, 623 (0% empty). Full tables in
`bench/engines.md`.

## Known traps

- **Engine suspension is burst-driven.** After 300 queries at ~1.2 s pacing,
  brave and google-cse reported "Suspended: too many requests" and duckduckgo
  returned CAPTCHA; a query can end up served by bing alone. SearXNG has no
  documented per-engine rate-limit setting in this pinned version (verify
  `search.suspended_times` in the image's default settings.yml before relying on
  it — earlier note says it does not exist). Mitigation today: more engines +
  searxng-proxy fallback + `tavilyd_engine_suspended` metric.
- **Proxy handshakes cost 1–5 s** per new CONNECT+TLS; reuse/keep-alive is
  mandatory for proxy-first discovery. The gateway uses a self-signed TLS cert
  (`PROXY_TLS_INSECURE=true` for the proxy transport only).
- **Pascal GPU (Quadro P4000, cc 6.1)** cannot run TEI's CUDA images. The
  `reranker-gpu` sidecar pins torch 2.1.2+cu121 (last sm_61 line) and FPs16 is
  only ~5% faster than FP32 there.
- **Disk space**: the build host is 48 GB and filled once (Go build cache 5.6 GB
  + docker). Fix: `go clean -cache`, `docker builder prune`; keep ~8 GB free.
- **Research create status**: the official SDK only accepts HTTP 200; the spec
  says 201. Default 200 via `RESEARCH_CREATE_STATUS`.
- **Cache warm-up is single-flight**: a concurrent duplicate of a cold query
  waits for the first computation, so "warm" means a later request.
- **Engine gauges** are per last query; a recovered engine is reset to 0 only on
  the next query that reports it.
- **Exa facade is not Exa**: no neural index, no `summary` synthesis, no
  pagination, `numResults` max 20, `costDollars.total` always 0. Do not publish
  it as the "Exa API" without that caveat.
- **Brave is IP-blocked**: direct "too many requests", proxied "timeout".
  SearXNG suspends it (now 120 s); it was removed from `SEARCH_ENGINES`.
- **Proxy-primary discovery can time out individual engines**: with
  `SEARXNG_URL=searxng-proxy`, a burst gave only duckduckgo (bing/brave/google/
  yahoo: timeout) and 3.4 s wall time for 5 results. The direct instance remains
  the fallback; per-engine timeouts are a P2 item.
- **Nemotron is a reasoning model by default.** It spends the token budget in
  `reasoning` and can return `content:null` until a long generation. Send
  `chat_template_kwargs: {"enable_thinking": false}` (the modelrouter channel
  has a param override for this) and use `LLM_THINKING=off`.
- **Silent env wiring bugs**: `SNIPPET_FALLBACK` existed as a struct field but the
  loader never read it, so an eval run silently used the wrong config. Any new
  env var needs a loader test, not just a struct field.
- **Minimal Compose is a separate profile, not a smaller full stack.**
  `docker-compose.minimal.yml` has two containers (`api` + `searxng`), no Redis,
  no key management, no browser/semantic/research. `/livez` is the healthcheck and
  stays 200; `/health` reports `down` because Redis is absent. Do not `--scale api`
  on it. See `docs/minimal.md`.
- **Snapshot identity shares `SNAPSHOT_TTL` with the payload.** A capture writes
  `snap:<date>:<params>`, `snapuid:<uid>` and `snapidx:<date>:<params>` with one TTL,
  so a UID never outlives the bytes it names — and shortening the TTL to save memory
  also shortens the audit trail an external system may be citing. The index is a
  read-modify-write under a process-local lock (at most 32 refs, rewritten per
  capture): two replicas capturing the same query in the same instant can lose one
  index line, and the orphaned record stays readable by its UID. `GET /snapshots/{uid}`
  reads the same cache as the payload, so it answers 404 in a deployment that lost
  Redis and restarted — the payload is gone as well.

## Pending (ordered)

P1. **Done.** The four named cases are clean under the current config (budget,
isro, monsoon: 5/5 relevant; openai: 4/5). Top-5 junk rate is 11.3% (11 of 60
queries have at least one zero), concentrated in generic company/profile pages,
not stale news. Decision: no date-aware scoring and no stricter absolute floor —
the remaining zero scores 0.476, above any safe floor that would not cut
relevant low-score results.

P2. **Done.** 2 engines per query round-robin (`SEARCH_ENGINES`,
`SEARCH_ENGINES_PER_QUERY`), 2 min cooldown on our side, `search.suspended_times`
verified in the pinned image (AccessDenied/TooManyRequests 180 s, Captcha
3600 s) and shortened to 120/600 s in `searxng/settings.yml`. Brave removed:
direct returns "too many requests", proxied "timeout". Invalid mojeek/startpage
entries removed.

P3. **Code done, targets missed.** Snippet TEI scoring now overlaps page fetches;
the extra pool is fetched lazily (max_results+2 up front, rest on backfill);
fast/ultra-fast use the direct SearXNG instance first. Measured after the
changes: basic p50 3168 ms / p95 5003, fast p50 2112 / p95 4651 (targets 1.8 s /
1.2 s). Search stage alone is 1.0–2.0 s; discovery is the floor.

P4. **Done.** 100 queries × 3 cold runs for old/floor0/new; mean and spread
reported above; worst-20 lists in `bench/quality/extended-*.json`. Floor=0 wins
P@5 (0.969 vs 0.902) and junk (3.1% vs 9.8%) once snippet fallback is wired.
