# Architecture

`tavilyd` is a single Go binary plus four sidecars. The binary owns the HTTP API,
discovery, extraction, ranking and caching; SearXNG, Redis, headless Chromium and
the GPU reranker are independent services on a private Compose network. Only
the API publishes a port.

## Topology

The deployment view — one edge, N replicas, shared services:

<p align="center">
  <img src="docs/assets/architecture.svg" alt="deployment topology: client, nginx edge, N api replicas, SearXNG, reranker, Chromium, Redis, Postgres" width="100%">
</p>

The request view — what happens inside one replica for a single search:

```mermaid
flowchart TB
    client["Tavily SDK / LangChain / LlamaIndex / curl"]
    subgraph api["api — Go, distroless nonroot :8080"]
        auth["auth + rate limit"]
        cache["LRU + Redis L2\nsingle-flight"]
        search["discovery\nengine rotation"]
        extract["extraction\ntier 1 + tier 2"]
        rerank["chunk + rerank\nTEI / BM25"]
    end
    searxng["searxng — direct\nJSON API"]
    searxngp["searxng-proxy — fallback\noutgoing.proxies"]
    redis["redis — cache, jobs,\nusage, feedback"]
    browser["chromium — chromedp\n:9222, tab pool"]
    relay["proxyrelay — CONNECT\nfor Chrome"]
    gpu["reranker — torch\nbge-reranker-v2-m3 FP16"]
    sites["target websites"]
    proxy["rotating proxy pool"]

    client -->|"POST /search /news /extract /map /crawl /research"| auth
    auth --> cache
    cache --> search
    search --> searxng
    search -.->|"empty / error"| searxngp
    searxngp --> proxy
    search --> extract
    extract -->|"tier 1: uTLS HTTP"| sites
    extract -->|"challenge / JS-only"| browser
    browser --> relay
    relay --> proxy
    extract --> rerank
    rerank --> gpu
    search --> redis
    cache --> redis
```

### Services

| service | image / build | role | published |
|---|---|---|---|
| `api` | `Dockerfile` → distroless | HTTP API, pipeline, metrics | `8080` (configurable) |
| `searxng` | `searxng/searxng:2026.11.21-c6ee3e9fd` | discovery, direct engines | no |
| `searxng-proxy` | same image + `PROXY_SEARXNG=on` | discovery through the proxy pool | no |
| `redis` | `redis:7.2.17-alpine` | cache, research jobs, usage, feedback | no |
| `browser` | `chromedp/headless-shell:159.0.8154.13` | tier-2 JS/challenge rendering | no |
| `proxyrelay` | `Dockerfile.relay` | authenticated CONNECT relay for Chrome | no |
| `reranker` | `reranker-gpu/Dockerfile` (torch 2.1.2+cu121) | `bge-reranker-v2-m3`, TEI-compatible `/rerank` | no |

### Minimal profile

`docker-compose.minimal.yml` is the same API image with only `api` + `searxng`.
It exists for onboarding and small VMs, not as a second architecture:

- `RERANK_PROVIDER=none` builds no TEI client, so checks never dial a missing
  reranker; ranking is in-process BM25.
- There is no Redis, so the cache is the per-process LRU, usage writes are
  best-effort with a 30 s cooldown, and `/health` reports `down` even though
  `/livez` and `/search` work.
- There is no Chromium, proxy relay or semantic layer; JavaScript-only pages are
  fetched as plain HTTP.
- One replica only: the rate limiter and cache are per process.

The full stack remains the deployment view above. The two-container guide,
including the SearXNG JSON-format requirement that otherwise turns a `403` into
the API's `502`, is [docs/minimal.md](docs/minimal.md).

## Architecture deep dives

| document | focus |
|---|---|
| [MCP architecture](docs/mcp-architecture.md) | stdio/HTTP adapter, JSON-RPC lifecycle, tools, security |
| [Search architecture](docs/search-architecture.md) | discovery, extraction tiers, reranking, floors, budgets |
| [GPU architecture](docs/tavilyd-gpu-architecture.md) | reranker sidecar, CDI, FP16, VRAM, BM25 fallback |
| [CPU architecture](docs/tavilyd-cpu-architecture.md) | CPU TEI override, batch limits, when to use it |

## `/search` request lifecycle

```mermaid
sequenceDiagram
    participant C as client
    participant A as api
    participant R as redis/LRU
    participant S as searxng
    participant W as websites
    participant B as chromium
    participant G as reranker
    C->>A: POST /search {query, depth, max_results}
    A->>A: auth + per-key token bucket
    A->>R: cache lookup (SHA-256 normalized query, 15 min)
    alt cache hit
        R-->>A: payload
        A-->>C: 200 (cache ~1 ms)
    else miss
        A->>A: single-flight claim
        A->>S: JSON discovery, 2 engines round-robin
        S-->>A: candidates + engines_used/unresponsive
        par hedged extraction
            A->>W: tier-1 HTTP (uTLS, 2 s/page)
            A->>B: tier-2 browser (4 s/page, max 8 tabs)
            A->>G: snippet-only cross-encoding (overlapped)
        end
        A->>G: chunk rerank (bge-reranker-v2-m3)
        A->>A: floors, backfill, assemble content
        A->>R: store payload + extracted markdown
        A-->>C: 200 + X-Timing
    end
```

1. **Auth and validation** — bearer key or legacy body `api_key`, constant-time
   compare; JSON body limit; unknown fields ignored.
2. **Cache** — SHA-256 of normalized query/depth/limits/domains/raw flag; Redis
   errors degrade to no-cache. Single-flight collapses identical cold requests.
3. **Discovery** — SearXNG JSON. Basic/advanced query the direct and proxied
   instances in parallel and merge by URL, so one blocked instance cannot reduce
   a query to a single engine. Two engines per query are picked round-robin
   from `SEARCH_ENGINES`; suspended engines get a 2-minute client-side cooldown.
   `fast`/`ultra-fast` try the direct instance first; `basic`/`advanced` use the
   proxied instance and fall back to direct.
4. **Extraction (hedged)** — one goroutine per candidate bounded by a semaphore
   and `errgroup`. Tier 1 is uTLS HTTP with browser-like headers, a 5 MB cap,
   charset detection, readability and Markdown cleanup. Tier 2 (advanced only)
   escalates short, challenged or non-HTML pages to Chromium with images, fonts,
   media and trackers blocked. Failed pages fall back to the discovery snippet
   when `SNIPPET_FALLBACK=true`.
5. **Chunking and reranking** — ~350-token chunks with 50 overlap, heading and
   paragraph boundaries. A lexical pre-filter selects the best 1 (basic) or 3
   (advanced) chunks per page; TEI scores them; BM25 is the fallback. Snippets
   are cross-encoded in one batch, overlapped with page fetching.
6. **Floors and backfill** — `MIN_RESULT_SCORE`, `MIN_RELATIVE_SCORE` and a
   separate snippet floor are applied. If too few results pass, unused
   candidates are fetched lazily; the pool is up to `2 × max_results`. Results
   are never padded by lowering the floor.

### Streaming and cancellation

Extraction streams documents over a channel. Once `max_results` usable pages
exist (or the stage deadline hits), stragglers are cancelled through the
request-scoped context. A hard 6 s request deadline returns partial results
where possible.

The research SSE response is the one streaming path that deliberately outlives
`HTTP_WRITE_TIMEOUT`: `http.Server.WriteTimeout` is an absolute deadline for the
whole response, so the handler clears its write deadline through
`http.ResponseController` (the HTTP/1.1 writer and the h2c writer both implement
`SetWriteDeadline`) and keeps a 15 s heartbeat. Every wrapper in the middleware
chain therefore exposes `Unwrap`, or the controller cannot reach the real writer
and the call fails with `ErrNotSupported`. A heartbeat that cannot be written
cancels the job, so a dead peer cannot pin a worker.

## Other endpoints

| endpoint | implementation |
|---|---|
| `POST /news` | the `/search` handler with the news intent (`searchIntent{topic: "news"}`): same cache, accounting and `SearchResponse`, provider query forced to `categories=news`; nothing else is forked |
| `POST /images` | one SearXNG `categories=images` request per query (1-10), at most four in flight, each with its own timeout derived from the request deadline: the image fields of a SearXNG result (`img_src`, `thumbnail_src`, `url`, `source`, `img_format`, `resolution`) are mapped onto image rows, deduplicated on the image URL and capped by `max_images`. No extraction, no reranking, no cache and no `SEARCH_ENGINES` intersection, because the configured list is a general-web set that can empty an image answer |
| `POST /extract` | same fetcher, per-request timeout ceiling, optional query reranking |
| `POST /exa/search` | Exa request/response shape mapped onto the local search pipeline |
| `POST /exa/contents` | Exa content request mapped onto the local extractor |
| `POST /map` | discovery + URL extraction, no page bodies |
| `POST /crawl` | bounded BFS from a root URL, depth/page caps |
| `POST /research` | queued job in a Redis backlog owned by the accepting replica, Qwen plan/search/read/reflect/write, Redis store, SSE |
| `GET /research/{id}` | 202 while pending, 200 when done/failed |
| `POST /keys`, `GET /keys`, `DELETE /keys/{id}` | managed keys in a Redis hash; mounted only when `ADMIN_KEY` is set, guarded by it, plaintext returned once |
| `GET /usage` | per-key counters; `?period=` selects a window, `?format=csv` (+ `from`/`to`) exports an invoice |
| `GET /health` `/livez` `/readyz` | core/optional dependency model |
| `GET /metrics` | internal Prometheus listener only |

## Structured extraction

`POST /extract` with `format: "json"` and a `json_schema` returns one object per
URL in `results[].json`. Two paths share the same validation: the model (when
`LLM_BASE_URL`/`LLM_API_KEY` are set and `EXTRACT_LLM` is on) fills arbitrary
schemas, and a deterministic field table (title, description, author, published
date, language, site name, word count, links, summary) keeps the feature working
without a model. `X-Extract-Mode` reports `llm` or `deterministic`; every schema
property is present with `null` for unknown values, and unsupported keywords
(`$ref`, `oneOf`, union types, more than one nesting level, >32 properties or
8 KiB) are a `400` naming the keyword. A failed URL keeps its entry in
`failed_results[]` and never gets a partial object.

## Exa facade

`/exa/search` and `/exa/contents` are compatibility adapters, not a second
search engine. They accept Exa's names (`query`, `numResults`, `type`,
`contents`, `ids`, `x-api-key`) and return Exa's envelope
(`results[]`, `highlights`, `text`, `publishedDate`, `requestId`, `statuses`,
`costDollars`). Mapping:

| Exa | local behavior |
|---|---|
| `type: lite` | `fast` depth |
| `type: auto` | `basic` depth |
| `type: deep` / `deep-lite` | `advanced` depth |
| `numResults` | default 10, clamped to local max 20 |
| `contents.text` | sets `include_raw_content`, returns `text` |
| `contents.highlights` | returns the ranked content as one highlight |
| `contents.summary` | accepted, not synthesized |
| `includeDomains` / `excludeDomains` / dates | passed through |
| `costDollars.total` | always `0` (our index, not Exa's paid API) |

The facade gets `RequestDeadline + 2s` (8s) because per-result image extraction
is kept on; Tavily endpoints retain the 6 s hard budget. Failures in
`/exa/contents` are listed under `statuses[]` rather than failing the response.

The facade is also where the semantic layer lives (`internal/embed`,
`internal/vector`). `type: neural|auto|deep` embeds the query and each candidate
(title plus snippet), blends cosine similarity with the lexical/rerank score
(`SEMANTIC_WEIGHT`, default 0.35) and reports `semantic_score` per result and
`resolvedSearchType` at the top level; every result also carries the blended
`score`. `POST /exa/findSimilar` answers from pages indexed by `/extract` and
`/exa/contents` and returns `404` for a URL it has never fetched. The store is
in-process and TTL-bounded (`SEMANTIC_INDEX_TTL`, `SEMANTIC_MAX_DOCS`), so each
replica has its own index; `vector.Store` is the seam for a pgvector backend
later. `EMBEDDINGS_URL` switches the embedder from the offline hash
implementation to any OpenAI-compatible endpoint.

## Concurrency and budgets

| control | default |
|---|---|
| request deadline | 6 s |
| tier-1 page timeout | 2 s (basic), 4 s (advanced) |
| browser tabs | 8 |
| fetch concurrency | 12 (production 16) |
| chunk caps | 24/page, 200/request |
| candidate pool | 2 × max_results, initial max_results + 2 |
| proxy retry budget | 1 per page |
| crawl/map concurrency per caller | 2 (`KEY_CRAWL_CONCURRENCY`, 0 disables) |
| rate-limit backend | `local` in-process bucket, or `redis` for one shared bucket |
| key snapshot trust window | 30 s (`KEY_CACHE_TTL`) |

Every outbound call takes a context. Goroutine lifetimes are bounded by the
request context or an explicit stage context; `goleak` covers key packages.

Two budgets are worth distinguishing, because they fail differently:

- **Per second** — the token bucket. Exceeding it is a client pacing problem, and
  the answer is `429` + `Retry-After`.
- **At a time** — `security.Concurrency`, applied only to `/crawl` and `/map`,
  which are the two endpoints that fan out into hundreds of fetches. The token
  bucket would happily let a caller start two crawls every second for ever; at
  twelve pages each that is the whole fetch pool, and the cost lands on everyone
  else's latency. `TryAcquire` is non-blocking: over the cap is a `429` with
  `X-Concurrency-Limit` / `X-Concurrency-In-Use`, not a queue. A queue would only
  move the unbounded resource from workers into memory, and the caller could not
  tell a slow start from a stuck one.

Both counters are per process. Two replicas allow twice the configured limit, which
is stated in the docs and is the same work item as the distributed rate limiter.

## Shutdown and request lifetime

Two lifetimes share the process, and they are deliberately built from different
parents:

| context | parent | cancelled by |
|---|---|---|
| `rootCtx` | signal context | `SIGTERM` / `SIGINT` — background components (cache, extractor, research, tracing) must stop |
| `requestCtx` | `context.WithoutCancel(rootCtx)` | only after the drain window, or a second signal |

Requests used to inherit `rootCtx`, which made `http.Server.Shutdown` pointless: the
signal killed every handler's context before the drain could wait for it, so a
restart truncated searches, crawls and SSE streams that the shutdown path claimed to
be finishing. The sequence is now:

1. `SIGTERM` → stop accepting, log the drain with its timeout.
2. `http.Server.Shutdown` waits up to `HTTP_SHUTDOWN_TIMEOUT` for handlers.
3. `stopRequests()` cancels `requestCtx`, which ends a stream that outlived the
   window; the process exits instead of hanging on a client that is not reading.
4. Internal listeners (`/metrics`, pprof) stop.

A second `SIGTERM`/`SIGINT` skips the wait: it cancels `requestCtx` and closes the
listener. `NotifyContext` is stopped after the first signal precisely so the second
one is visible. `cmd/server/main_test.go` asserts both wirings, including a control
case that fails if the two contexts are ever re-merged.

## Caching

| layer | key | TTL |
|---|---|---|
| in-process LRU | normalized search request | 15 min |
| Redis search payload | same | 15 min |
| extracted markdown | URL + cache version | 24 h |
| negative extraction | URL | 5 min |
| research job | job id | 24 h |
| idempotency record | caller identity + `Idempotency-Key` | `IDEMPOTENCY_TTL` (24 h) |

`CACHE_VERSION` invalidates stale extraction/cleanup output after a pipeline
change. Redis failures never turn into a 5xx; the service runs cacheless.

The search key covers every field that changes the response — depth, topic,
result count, domains, chunks, date filters, country, language, safe search and
the favicon/published-date toggles — so one caller's filtered or shaped result is
never served to another. `include_answer` is generated **inside** the cached
payload, which is what keeps a cache hit from paying for a second LLM call, and
the answer's tokens are recorded only on generation.

Idempotent replay reuses the same store: the record is the full response
(status, allowlisted headers, body) keyed by caller identity plus the
`Idempotency-Key` header. It is written only for completed 2xx/4xx responses;
5xx, event streams and bodies above 4 MiB are not stored, and concurrent
duplicates are collapsed in-process with `singleflight` before the handler runs.

## Security

- **SSRF**: resolve once, reject private/loopback/link-local/CGNAT/metadata
  ranges, pin the validated IP through a `net.Dialer.Control` hook, re-validate
  every redirect, cap redirects. Optional allowlist for private targets.
- **Auth**: constant-time, hash-first comparison against every configured key; auth
  is disabled only when `API_KEY` is unset and no key store is configured (a startup
  warning is logged). Two kinds of credential are accepted: the bootstrap keys from
  `API_KEY`, and managed keys issued through `POST /keys`.
- **Managed keys**: records live in one Redis hash (`apikeys:v1`) addressed by the
  first 16 hex characters of the token's SHA-256. The secret is never stored, so a
  Redis dump cannot be replayed and a lost key can only be replaced. `ADMIN_KEY`
  guards the management routes, is rejected on every billable route, and the routes
  are not mounted at all when it is unset (`404`, not a locked door). Administrative
  reads reload from Redis before acting, so a key created on one replica can be
  revoked on another immediately; authentication reads the cached snapshot instead,
  so a Redis blip does not log every customer out.
- **Rate limiting**: token bucket named after the **verified** credential, taken
  from the request context that `APIKeyContextMiddleware` populates. An
  unverified `Authorization` header falls back to one bucket per peer address, so
  inventing keys cannot mint quota or grow the bucket map; pruning runs on a
  schedule instead of on every call. `429` with `Retry-After`. A managed key can
  carry its own `rate_limit_rps`/`rate_limit_burst`; the override is enforced
  even when the service-wide limit is set to 0, and each key's bucket is
  independent of every other key's.
- **Research access**: `GET /research/{id}` authenticates before anything else and
  compares the job's owner with the caller's identity, answering `404` rather than
  `403` so an id is not confirmed to exist. Jobs written before identities were
  tracked carry the `anonymous` marker and stay readable.
- **Idempotency**: replay keys are scoped per caller and hashed before they touch
  Redis; the raw key never appears in a store key or a log line.
- **Containers**: nonroot distroless API, read-only rootfs, `cap_drop: ALL`,
  `no-new-privileges`, internal-only sidecars.
- **Logging**: API keys and full page bodies are never logged; proxy credentials
  are redacted.

## Observability

- `log/slog` JSON logs, request id, matched route, method, status, `outcome`
  (`ok` / `client_error` / `server_error` / `panic`), stage timings.
- One extra structured line per failed request with the wrapped cause; 5xx at
  `ERROR`, other 4xx at `INFO`, and 401/404/429 at `DEBUG`.
- Recovered panics log the stack trace, not just the panic value.
- Error bodies carry the same `request_id` as the log line and the header, so a
  customer report is one grep away.
- Prometheus: HTTP, per-stage duration, cache, extraction outcomes, rerank,
  dependency health, engine suspensions, proxy outcomes.
- `X-Timing: cache=…;search=…;tier1=…;tier2=…;rerank=…;total=…` on responses.
- `X-Rerank-Engine` / `X-Rerank-Degraded` / `X-Rerank-Reason` name the scorer that
  ranked the request, so a BM25 fallback is visible to the caller and not only in
  the log.
- Optional OTLP tracing (`OTEL_ENABLED`), pprof on an internal-only port.
- `/health` separates **core** (redis, searxng, reranker, browser) from
  **optional** (llm, proxy, engines). Optional failures appear under
  `optional_degraded` without flipping overall status.

## Key design decisions and trade-offs

| decision | why |
|---|---|
| Own GPU reranker instead of TEI CUDA | the P4000 is cc 6.1; TEI CUDA images need ≥7.0 |
| Snippet fallback + snippet cross-encoding | extraction failures no longer shrink result counts; BM25 stopword false positives removed |
| Engine rotation with cooldown | one blocked engine (brave) must not stall every query |
| Proxy-primary `basic`, direct-first `fast` | quality for deep search, latency for fast |
| Lexical pre-filter before TEI | cross-encoder cost is linear in tokens; 1/3 chunks per page keeps p50 within budget |
| Floor + lazy backfill | never pad with junk; return fewer results if needed |
| `include_answer` 1.5 s cap | answers are a bonus, not a blocker for search |
| Two key kinds, `API_KEY` never retired | an operator migrating to managed keys must not be able to lock themselves out of their own API |
| Administration reads Redis, authentication caches | a revoke that reports success against a stale snapshot is worse than a `503`; a `401` storm during a cache blip is worse than a few seconds of stale auth |
| `last_seen` in its own hash field | writing it inside the record made a background timestamp the thing that could undo a revocation |
| Refuse over-cap crawls instead of queueing | a queue hides the bound; the caller needs to know whether to wait or to stop |
| Admin responses excluded from idempotent replay | replaying a `201` would keep a plaintext key in Redis for the whole TTL and skip the handler's authorization |

## Known limitations

- Cold `basic` p50 is ~2.8 s and `fast` ~2.1 s on the current deployment —
  above the original targets; discovery is the floor (see `BENCHMARKS.md`).
- Proxy TLS handshakes cost 1–5 s; per-engine timeouts still show up under load.
- Brave is IP-blocked in this deployment and is excluded from `SEARCH_ENGINES`.
- The uTLS path speaks HTTP/1.1; HTTP/2 fingerprinting is out of scope.
- A stream whose peer goes silent without closing is detected by the 15 s
  heartbeat, not immediately; the write deadline is deliberately cleared for the
  lifetime of the SSE response.
- Idempotent replay is stored in the shared cache, so with Redis down only the
  in-process LRU can serve a retry (a restart loses the window).
- Token counts for chunking are estimated (`CHARS_PER_TOKEN`), not tokenizer-exact.
- `include_images` is best-effort; image extraction depends on the page markup.
- The Exa facade is not Exa's neural index: no `summary` synthesis, no
  pagination, and `numResults` is capped at 20. It gets an 8 s deadline so
  image extraction can finish.
- The rate limiter counts in memory by default: `N` replicas allow `N` times the
  configured limit. `RATE_LIMIT_BACKEND=redis` removes that for the request rate
  (one shared token bucket, fail-open on a Redis outage); the per-caller crawl/map
  cap is still per process and is the remaining piece of the same work item.
- More than one replica on one host needs distinct `METRICS_ADDR` / `PPROF_ADDR`;
  inside containers the namespaces already separate them. See `docs/SCALING.md`.
- The research backlog is per replica, not a single shared stream. That keeps the SSE
  subscriber and its worker in one process; the cost is that a job waits for its own
  replica unless that replica dies, at which point a sibling adopts it after roughly
  half a minute. A shared stream would start jobs faster and break streaming.
- Managed keys live in Redis by default, which is a cache: losing that instance
  loses the records. `KEY_STORE=postgres` moves them to an `api_keys` table, which is
  the system of record for identity; the audit half of that roadmap item is still
  outstanding.
- The extractor builds its fetch pool per call, so `KEY_CRAWL_CONCURRENCY` bounds
  how many crawls one caller may *run*, not how many sockets a single crawl opens.
  A global fetch ceiling is the next step if one crawl ever needs bounding.
- The CSV export covers at most 24 months per request, and a range is CSV-only:
  the JSON body is a single object that existing clients parse.
