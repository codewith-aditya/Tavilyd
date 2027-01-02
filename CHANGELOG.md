# Changelog

All notable changes to this project. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow the
tag this repository was cut from.

## Unreleased

_Nothing yet._

## 1.3.0 — 2027-01-02

### Added

- **`POST /images` and the `tavily-search-images` MCP tool.** A dedicated image
  search instead of a flag on `/search`: one SearXNG request per query with
  `categories=images` (1-10 `queries` of at most 512 characters, `max_images`
  1-20 default 5, `time_range` plus the `/news` `days` mapping, `session_id`),
  at most four queries in flight, each with its own timeout derived from the
  request deadline. The response is one block per query carrying
  `status` (`success`/`failed`/`timeout`), `images` and `error`, with rows mapped
  from SearXNG's own fields (`img_src` to `url`, `thumbnail_src` to `thumbnail`,
  `url` to `source_url`, `source`, `img_format` to an upper-case `format`, and
  `resolution` to `width`/`height` for `3840x2160`, `3840×2160` and `481 x 206`
  alike), deduplicated on the image URL and capped by `max_images`. A row without
  an image URL is dropped, so `url` is never empty, and unknown dimensions are
  omitted rather than sent as zero. One failed query is a per-query status, not a
  failed call; a `502` is reserved for a call where every query failed for a
  reason other than a timeout, and a timeout is always per query. The handler
  never sends the general `SEARCH_ENGINES` list, never fetches the images, and
  neither caches nor reranks them. `cmd/mcp` gains a seventh tool,
  `tavily-search-images`, with the same `queries`/`max_images`/`time_range`/
  `days` schema, plus an OpenAPI path (`/images` in the vendored spec) and a
  contract test.
- **OpenAI-compatible chat gateway (`cmd/chatproxy`).** A new, standard-library
  binary that serves `POST /v1/chat/completions` (plus `/chat/completions`,
  `GET /v1/models` and `/healthz`) against any OpenAI-compatible model server and
  injects exactly three local tools - `search`, `news`, `crawl` - answered by the
  tavilyd API. Tool calls are executed and looped up to `CHATPROXY_MAX_ROUNDS`
  (then a `tool_choice: "none"` round forces an answer); streaming forwards text
  deltas as they arrive while intercepting only the gateway tools; the client's
  own tools and `tool_choice` are preserved and a client-owned call is always
  handed back. `session_id` (body or `X-Session-Id`) is generated when absent,
  echoed in `X-Session-Id` and sent with every tool call. Gateway auth
  (`CHATPROXY_AUTH_KEYS`), request/response size caps and OpenAI-shaped errors
  are built in; the upstream key is never logged, never returned and redacted
  out of upstream error text. The news tool falls back to `/search` with
  `topic=news` until a `/news` route ships. Ships as `Dockerfile.chatproxy`, a
  `chat` compose profile and `make chatproxy`; `docs/chat-proxy.md` documents the
  loop, the limits and the error codes.
- **Two-container minimal profile.** `docker-compose.minimal.yml` serves BM25-only
  search with just `api` + `searxng`: no Redis, no GPU reranker, no Chromium, no
  edge. `RERANK_PROVIDER=none` builds no TEI client at all, the cache falls back to
  the in-process LRU, and usage writes cool down for 30 s after a failure so a
  Redis-less deployment does not pay a dial timeout on every request. The profile
  keeps `snapshot_uid`, the ranking headers and the normal Tavily schema; its
  limits and the JSON-format/502 troubleshooting are in `docs/minimal.md`.
- **MCP human approval for large crawls.** `tavily-crawl` now returns
  `approval_required` with a signed, single-use, five-minute token when the
  effective limit exceeds `TAVILYD_MCP_CRAWL_APPROVAL_LIMIT` (default 25) or the
  depth exceeds 2. The new `tavily-crawl-confirm` tool executes the exact approved
  arguments; tampered, expired, reused or mismatched tokens are rejected. An
  optional JSONL audit log records requested/approved/executed/rejected events.
- **Ranking provenance headers.** `POST /search` and `POST /exa/search` now carry
  `X-Rerank-Engine` (`tei`/`bm25`/`none`), `X-Rerank-Degraded` and, when the
  ranking is not the GPU's, `X-Rerank-Reason` (`tei_unavailable`, `tei_disabled`,
  `fast_depth`, `deadline`, `no_extracted_pages`, `no_candidates`). The values come
  from the scoring call itself, are stored with the cached payload and are also
  reported in a stream's `done` event, so a degraded reranker is visible to the
  caller instead of only in the log. `rerank.Scorer.Rerank` keeps its signature;
  `RerankWithMeta` returns the provenance next to the scores.
- **`debug_ranking` ranking comparison.** `POST /search` with
  `"debug_ranking": true`, authenticated with the admin credential (`ADMIN_KEY`),
  re-scores the captured candidate passages with the GPU cross-encoder and with
  BM25 and returns `ranking_compare` (`gpu_top3`, `bm25_top3`, `overlap`, and a
  `reason` when the GPU leg is unavailable). It costs one extra GPU pass, never
  reorders `results`, bypasses the search cache and is rejected for
  `snapshot_id`/`index_only` combinations.
- **Snapshot UIDs.** Every captured search snapshot now mints a stable unique ID,
  `snap_<YYYYMMDD>T<hhmmss>_<16 hex>` (64 bits of `crypto/rand`), returned as
  `snapshot_uid` in the `/search` response and as `X-Snapshot-UID`, on the capture and
  on the replay. Two captures of the same query on the same day get distinct UIDs;
  a date replay reports the newest capture for that date and parameter set,
  deterministically (`captured_at`, then the UID as the tie-break). The audit record -
  uid, date, query, `captured_at`, `expires_at`, cache key, params hash and the
  capturing key's fingerprint - is stored beside the payload under the same
  `SNAPSHOT_TTL`, so identity and payload expire together. No UID is minted for a
  cache hit, `?nocache=1`, a partial payload or a streamed search.
- **`GET /snapshots/{uid}`.** Reads the provenance of one capture: metadata only,
  never results, the same credential as a replay, no credits. Unknown, expired,
  malformed and other-tenant UIDs are all `404 Snapshot not found`.
- Scope is stated, not faked: extracting a snapshot (`extract_depth: "snapshot"`) is
  a date-bounded view of the page cache rather than a captured record, so it carries
  no UID. A `snap_...` value in an audit trail always names a captured search.
- **`POST /news`.** A dedicated news endpoint that is not a second pipeline:
  `HandleSearch` was factored into one handler plus a small `searchIntent`, and
  `/news` runs it with `topic` forced to `news`, so the provider query carries
  `categories=news` whatever the body says. Same authentication, same body fields,
  same cache, same credit accounting, same `SearchResponse` object - and therefore
  the same cache entry as `POST /search` with `topic: "news"`, which is asserted by
  test. The news intent also turns `include_published_date` on (Tavily documents it
  as automatic for the news topic, and the pipeline already attached the date) and
  honours `days` by rounding it **up** to the smallest containing `time_range`
  (1 -> `day`, 2-7 -> `week`, 8-31 -> `month`, 32-365 -> `year`, more than a year ->
  no filter, bounded to 1-3650). An explicit `time_range`/`start_date`/`end_date`
  always wins over `days`.
- **`session_id`, a stable opaque client session.** `POST /search`, `/news`,
  `/crawl`, `/map` and `POST /research` accept an optional opaque string (max 128
  chars of `[A-Za-z0-9._:-]`) either as the `session_id` body field or as the
  `X-Session-Id` request header - the header Tavily already documents for
  `/feedback`, so an SDK that sets it needs no change. The value is echoed as
  `session_id` (omitempty) and `X-Session-Id` on the response, including the error
  paths that run after validation and an idempotent replay
  (`X-Session-Id` joined the replayed headers). It is metadata only: it is not part
  of the search cache key, so two identical queries that differ only in session id
  share one cached payload and one credit, and the cache hit echoes the session of
  the request that read it; it never reaches SearXNG (the discovery query is built
  from the validated parameters), never changes ranking or ordering, and is never
  written to a cache key. Research persists it on the job, so
  `GET /research/{request_id}` returns it minutes after the create. Values with
  whitespace, control characters, other punctuation or non-ASCII bytes are a `400`,
  as are values that look like personal data (no letter at all: `4155550123`,
  `123-45-6789`, `10.0.0.1`) or contain nine or more consecutive digits; a body
  value and a header value on the same request must agree.


### Compatibility

- The date key `snap:<YYYYMMDD>:<key>` is unchanged, so a capture made before this
  release replays with a `200` and no `snapshot_uid`. Nothing has to be migrated and
  no client has to change.
- `POST /news` and `session_id` are additions: an existing client sends neither and
  sees no change (`session_id` is omitted from the body and unset in the headers
  when absent). One cache-key consequence is worth knowing: `/search` with
  `topic: "news"` now normalizes `include_published_date` to `true`, because the
  payload already carried the dates for that topic, so those entries are recomputed
  once after the upgrade; for the same reason a news snapshot captured before this
  release *without* an explicit `include_published_date: true` answers `404` on
  replay (capture it again for that date), while a snapshot of any other topic keeps
  replaying unchanged. `days` used to be accepted and ignored; on the news topic it
  now narrows the provider query, and on a general search it is still ignored.

## 1.2.0 — 2026-12-29

Nine releases' worth of features in one: snapshots, browsing research, guardrails,
streaming, per-key limits, structured extraction and a real semantic layer. The
wire remains Tavily-compatible; every addition is a new field or a new opt-in.

### Added

- **`POST /images` and the `tavily-search-images` MCP tool.** A dedicated image
  search instead of a flag on `/search`: one SearXNG request per query with
  `categories=images` (1-10 `queries` of at most 512 characters, `max_images`
  1-20 default 5, `time_range` plus the `/news` `days` mapping, `session_id`),
  at most four queries in flight, each with its own timeout derived from the
  request deadline. The response is one block per query carrying
  `status` (`success`/`failed`/`timeout`), `images` and `error`, with rows mapped
  from SearXNG's own fields (`img_src` to `url`, `thumbnail_src` to `thumbnail`,
  `url` to `source_url`, `source`, `img_format` to an upper-case `format`, and
  `resolution` to `width`/`height` for `3840x2160`, `3840×2160` and `481 x 206`
  alike), deduplicated on the image URL and capped by `max_images`. A row without
  an image URL is dropped, so `url` is never empty, and unknown dimensions are
  omitted rather than sent as zero. One failed query is a per-query status, not a
  failed call; a `502` is reserved for a call where every query failed for a
  reason other than a timeout, and a timeout is always per query. The handler
  never sends the general `SEARCH_ENGINES` list, never fetches the images, and
  neither caches nor reranks them. `cmd/mcp` gains a seventh tool,
  `tavily-search-images`, with the same `queries`/`max_images`/`time_range`/
  `days` schema, plus an OpenAPI path (`/images` in the vendored spec) and a
  contract test.
- **Browsing in research.** `POST /research` accepts `browse: true`: the agent
  opens up to three of its sources in a bounded browser session, reads each page,
  follows at most two same-host links (preferring `next`/`page`/`docs`) and folds
  the text into its evidence. Sources reached that way carry `via: "browse"` and,
  when `security.ScanInjection` flagged the page, an injection report; jobs report
  `browse_steps` and `browse_fallback` when the browser was unavailable or the
  policy refused. Everything stays inside `BROWSE_MAX_STEPS`, `BROWSE_BUDGET`,
  `BROWSE_MAX_BYTES`, `BROWSE_ALLOWED_HOSTS` and `BROWSE_MAX_SESSIONS`, and a job
  never depends on the browser: without one it runs the search-only loop.
  Counted in `tavilyd_browse_steps_total` / `tavilyd_browse_fallback_total`.
- **Per-key rate limits.** `POST /keys` accepts `rate_limit_rps` (0.1-1000) and
  `rate_limit_burst` (1-10000); both are stored with the record in Redis and
  Postgres, echoed by `GET /keys`, and enforced per key instead of per process.
  Zero inherits the service-wide `RATE_LIMIT_*` values. A refused request is the
  usual `429` with `Retry-After`, counted in
  `tavilyd_per_key_rate_limited_total`.
- **Structured extraction.** `POST /extract` with `format: "json"` and a
  `json_schema` returns one object per URL in `results[].json`. The model fills
  arbitrary schemas when `LLM_BASE_URL`/`LLM_API_KEY` are set; otherwise a
  deterministic field table (title, description, author, published date,
  language, site name, word count, links, summary) keeps the feature working
  offline. `X-Extract-Mode` says which path ran.
- **Semantic Exa facade.** `POST /exa/search` with `type: neural|auto|deep`
  blends an embedding score into the ranking and reports `semantic_score` and
  `resolvedSearchType`; every result carries `score`. `POST /exa/findSimilar`
  returns neighbours from pages indexed by `/extract` and `/exa/contents`, or a
  `404` - it never invents them. `EMBEDDINGS_URL` selects an OpenAI-compatible
  embedder; the default hashes tokens locally so the layer works without a
  model, and the package comment states that limitation.

- **Streaming search.** `POST /search` with `"stream": true` answers with SSE:
  a `discovery` stage as soon as the engines reply, a `results` stage after
  extraction and reranking, an optional `answer`, and a `done` event carrying the
  ordinary JSON body plus timing and credits. A cache hit short-circuits to
  `results` with `cached: true`; failures after the headers arrive as an `error`
  event instead of a truncated body. The pipeline, cache key and billing are
  unchanged.

- **Snapshots.** `search_depth: "snapshot"` with `snapshot_id: YYYYMMDD` replays a
  search captured on that date and never touches discovery or the live web;
  `extract_depth: "snapshot"` does the same for extraction, cache-only and bounded by
  the capture day. Missing dates answer 404 instead of substituting fresh data.
- **Guardrails.** `PII_BLOCK` refuses queries carrying an email, phone, card, SSN or
  IBAN before they reach an engine, with a typed error and `X-PII-Detected`;
  `INJECTION_SCAN` labels fetched content that tries to steer a model and
  `INJECTION_BLOCK` drops it. Both are heuristics and both are configurable.

### Changed

- Answers are grounded in the source title, URL and a 1,200-character excerpt
  (six sources) and asked to cite `[n]`. The previous prompt sent only URLs and
  800 characters, which made the model refuse questions the result set covered.

### Notes

- The semantic index is in-process and per replica; a pgvector-backed `Store` is
  the documented next step, not part of this change.
- `GET /usage` still reports the service-wide `rate_limit` values; per-key
  reporting is a response-shape change and belongs with the billing work.

## 1.1.1 — 2026-12-27

A correctness release for research. Two counter leaks turned the per-key limit
into a permanent 429, and the two refusals behind that 429 now say which one they
are.

### Fixed

- **A permanent `429 research queue is full` after two requests.** The per-key counter
  leaked in two places: the stored job carried no key (`Job.Key` is `json:"-"`, and the
  Redis record was the struct itself), so a worker reloaded it with an empty owner and
  counted the wrong entry; and cancelling a queued job removed the id without returning
  its slot, which the SSE disconnect path did routinely. The stored record now keeps the
  key behind a wrapper (the API body still has none), the worker no longer counts a job
  `Create` already counted, and a queued cancel releases its slot.
- **The two 429s are now distinguishable.** "Busy" covered both "your key has its jobs
  running" and "the backlog is full", which sent callers to the wrong remedy. Each has
  its own message with the actual numbers, its own `Retry-After` (10s vs 2s), an
  `X-Research-Reason` header, and a `tavilyd_research_rejected_total{reason}` counter.
  `errors.Is(err, research.ErrBusy)` still matches both.

### Tests

- Seven tests around the counter (store round-trip, worker load, queued and running
  cancel, legacy records) and three around the refusal shape (both messages, both retry
  hints, the 503 that is not a refusal). The counter tests fail on the previous tree and
  pass now; the queue tests also reset their Redis namespace, because `Reclaim` scans by
  prefix and a leftover key from an interrupted run used to break the suite.

## 1.1.0 — 2026-12-27

Phase 1 and Phase 2 of the roadmap, in one release: managed API keys, invoice export, per-caller
concurrency caps, a shared rate limiter, a durable research queue, a real system of record for keys,
multi-replica operation behind a load balancer, and the concurrency and shutdown fixes that made the
research pipeline trustworthy. Every item below is covered by tests and verified against a running stack.

### Added

- **`POST /images` and the `tavily-search-images` MCP tool.** A dedicated image
  search instead of a flag on `/search`: one SearXNG request per query with
  `categories=images` (1-10 `queries` of at most 512 characters, `max_images`
  1-20 default 5, `time_range` plus the `/news` `days` mapping, `session_id`),
  at most four queries in flight, each with its own timeout derived from the
  request deadline. The response is one block per query carrying
  `status` (`success`/`failed`/`timeout`), `images` and `error`, with rows mapped
  from SearXNG's own fields (`img_src` to `url`, `thumbnail_src` to `thumbnail`,
  `url` to `source_url`, `source`, `img_format` to an upper-case `format`, and
  `resolution` to `width`/`height` for `3840x2160`, `3840×2160` and `481 x 206`
  alike), deduplicated on the image URL and capped by `max_images`. A row without
  an image URL is dropped, so `url` is never empty, and unknown dimensions are
  omitted rather than sent as zero. One failed query is a per-query status, not a
  failed call; a `502` is reserved for a call where every query failed for a
  reason other than a timeout, and a timeout is always per query. The handler
  never sends the general `SEARCH_ENGINES` list, never fetches the images, and
  neither caches nor reranks them. `cmd/mcp` gains a seventh tool,
  `tavily-search-images`, with the same `queries`/`max_images`/`time_range`/
  `days` schema, plus an OpenAPI path (`/images` in the vendored spec) and a
  contract test.
- **Postgres as the key store (`KEY_STORE=postgres`).** The `KeyBackend` interface
  gained a second implementation: one `api_keys` table, created on startup, with a
  partial index on live rows and a single-column `UPDATE` for `last_seen` so a
  background timestamp write cannot clear a revocation. Redis stays the default and
  remains the cache, the queue and the counters; Postgres is for identity that must
  survive a `FLUSHALL` or a replaced instance. Timestamps are now recorded at
  microsecond precision (`nowStamp`) because that is what `timestamptz` keeps - a
  round-trip test caught an idempotent revoke answering differently on the second call.

- **Multiple replicas behind a load balancer.** `docker compose up -d --scale api=3`
  now works: the `api` service no longer fixes a `container_name` or a published
  port, and a new `edge` service (nginx) owns the public port and balances across
  every replica - least-conn, two failures before a replica is parked, retry on the
  next one, keep-alive upstreams, and buffering off for `/research`. Config lives in
  `deploy/nginx/tavilyd-lb.conf`, and `docs/SCALING.md` lists what is shared (keys,
  rate limit, cache, usage, research) and what is per replica (LRU, crawl counter,
  backlog ownership, metrics ports).

- **The research queue survives a restart and a dead replica.** The backlog moved from
  an in-process channel to Redis, one list per replica
  (`research:q:v1:<replica>`), with in-flight ids in a processing list and a 15s
  liveness key. `Pop` is a single `BLMOVE`, so a worker that dies mid-run leaves the
  job recoverable instead of stranded in `in_progress`; a supervisor adopts both lists
  of any replica whose liveness key expired, atomically per id. New `REPLICA_ID`
  (default derived from hostname and address, and it must be stable across restarts).
  Execution stays on the replica that accepted the request while it lives, because the
  SSE subscriber does; after a failover `GET /research/{id}` reports the result.

- **Optional shared rate limiting (`RATE_LIMIT_BACKEND=redis`).** The token bucket
  can live in Redis, so two replicas enforce one limit instead of two. Same
  algorithm and headers as the local bucket; the difference is that `rps` is now a
  deployment-wide number. It fails open on a Redis error (counted in
  `tavilyd_rate_limit_fallback_total`, logged once per 30s, with a 5s cooldown and a
  120ms deadline per call: measured 126ms once per cooldown window instead of 1.7s
  per request), and buckets expire so the keyspace stays proportional to active
  callers. `local` stays the default: it is
  exact, free, and correct on a single replica.
- **Per-key concurrency cap on `/crawl` and `/map`.** `KEY_CRAWL_CONCURRENCY`
  (default `2`, `0` disables) limits how many of those two fan-out requests one
  caller may have running at once; the excess is refused with `429`,
  `Retry-After`, `X-Concurrency-Limit` and `X-Concurrency-In-Use`. Rate limiting
  bounds requests per second, which still allowed a dozen crawls to own the fetch
  pool. The counter is per process and is released however the request ends.
- **Invoice export: `GET /usage?format=csv`.** The same counters as a downloadable
  CSV, one row per calendar month, plus `?from=YYYY-MM&to=YYYY-MM` for a range with
  a `total` row (capped at 24 months). Identity is the key fingerprint, never the
  token, because an export is emailed and archived. `credits_remaining` is filled
  only on the row whose window is the enforced quota window. The JSON view is
  unchanged, and `?period=` together with `from`/`to` is a `400`.
- **Key management API.** `POST /keys` issues a key and returns the plaintext
  exactly once, `GET /keys` lists records (never a secret) and
  `DELETE /keys/{id}` revokes one. Opt-in: `ADMIN_KEY` (16+ characters) plus
  `REDIS_URL`; without it the routes are not mounted and `/keys` answers `404`.
  Records live in one Redis hash addressed by the SHA-256 fingerprint of the
  token, which is also the record id. `API_KEY` stays valid as the bootstrap key,
  and `ADMIN_KEY` is rejected on every billable route. `KEY_PREFIX`,
  `KEY_CACHE_TTL` (worst-case revocation delay, default `30s`) and
  `MAX_API_KEYS` are new settings; a full store answers `409`, an unreachable one
  `503`.
- **`Idempotency-Key` on every `POST`.** The first execution's response is stored
  for `IDEMPOTENCY_TTL` (default `24h`) and replayed for retries from the same
  caller, marked with `X-Idempotent-Replay: true`. No duplicate research job and
  no second credit charge. A `5xx` is never stored, concurrent duplicates are
  serialised in-process, and event streams or bodies above 4 MiB fall back to a
  real execution. Keys are hashed before they reach Redis.
- **Billing windows on `GET /usage`.** `?period=month` and `?period=YYYY-MM` read
  the calendar-month counters; responses carry `period_start`, `period_end`,
  `quota_period` and `quota_period_label`. The default (`?period=all`) is
  unchanged. Counters are written to both buckets in one Redis pipeline, so a new
  month starts at zero without a reset job.
- **Monthly quota.** `CREDIT_LIMIT_PERIOD=month` with `CREDIT_LIMIT_MONTHLY`
  enforces a per-calendar-month cap; the default stays the lifetime
  `CREDIT_LIMIT`, so existing deployments are unaffected.
- `X-Request-ID` is echoed in error bodies, next to `detail.error`, so a client
  report maps to one log line.

### Changed

- `max_results` is validated as **1–20**. `0` returns `400` instead of an empty
  payload that was then cached under the same key as a normal 5-result query.
- `include_answer` is generated **inside** the cached search payload, so a cache
  hit no longer pays for a second LLM call; the answer's tokens are recorded only
  on generation. Missing answers report `X-Answer-Status: unavailable` instead of
  silently returning `null`.
- Rate-limit buckets are named after the **verified** key. An unverified
  `Authorization` header now falls back to one bucket per peer address, and
  buckets are pruned on a schedule instead of on every request.
- Failed requests log one structured line with the matched route, the status, an
  `outcome` label and the wrapped cause. Levels: 5xx `ERROR`, other 4xx `INFO`,
  401/404/429 `DEBUG`. Recovered panics log a stack trace.

### Fixed

- **A running research job was read and written without a lock.** `GET
  /research/{id}` copied the `*Job` after releasing `Manager.mu`, while the worker
  was still rewriting `Status`, `Content` and `Sources` on the same object, and the
  engine wrote those fields directly from its own goroutine. The read now happens
  under the lock and returns a deep copy (`Job.Clone`), the engine reports its
  writes through a `JobWriter` the manager wires to the same mutex, and the store
  write gets a snapshot instead of the live object. `-race` on CI is the check.
- **SIGTERM drains instead of aborting.** Every request inherited the context the
  signal cancelled, so `http.Server.Shutdown` had nothing healthy left to wait for:
  a restart truncated in-flight searches, crawls and SSE streams instead of letting
  them finish inside `HTTP_SHUTDOWN_TIMEOUT`. Requests now inherit a separate
  context that is cancelled only after the drain window, or immediately by a second
  signal. Covered by `cmd/server/main_test.go`, including a control case that fails
  if the two contexts are ever re-merged.
- **Administrative key calls no longer act on a stale snapshot.** Verified against
  a real Redis with two replicas: a key issued on one replica could not be revoked
  on another until `KEY_CACHE_TTL` elapsed, because the second replica answered
  from the map it had loaded before the create (a `404` for a key that existed).
  `POST /keys`, `GET /keys` and `DELETE /keys/{id}` now reload from Redis first and
  answer `503` if that read fails, instead of reporting success against stale data.
  Authentication still reads the snapshot, so an outage does not log customers out.
- **A `last_seen` write can no longer undo a revocation.** The timestamp lives in
  its own hash (`apikeys:v1:seen`) and is written with a field-level `HSET`, so the
  record - and its `revoked` flag - is never rewritten by a background write.
- **Research jobs no longer accumulate in memory.** `research.Manager` kept every
  job it ever created in one Go map and nothing removed them: `RESEARCH_RESULT_TTL`
  expires the Redis copy of a job, not the heap entry, so a deployment with
  research enabled leaked one `Job` - the full report text included - per request
  until it was restarted. Terminal jobs (completed, failed, cancelled) are now
  dropped once older than `RESEARCH_JOB_TTL` (default `30m`, minimum `1m`, `0`
  disables) and the map is capped by `RESEARCH_MAX_JOBS` (default `500`, `0`
  disables), oldest finished first; a queued or running job is never evicted. A
  sweeper runs every `RESEARCH_JOB_TTL/4` clamped to `[10s, 1m]` (`30s` when
  eviction is disabled) and logs one line only when it removed something. Polling
  is unchanged: `GET /research/{id}` still answers from Redis after an eviction,
  until `RESEARCH_RESULT_TTL` removes the stored copy.


- `GET /research/{id}` now authenticates and enforces job ownership (`404` for
  another key's job); jobs stored before identities existed stay readable.
- A missing research manager no longer panics: `LLM_ENABLED=false` returned a
  recovered `500`, now `503`.
- The search cache key covers country, language, safe-search and the
  favicon/published-date toggles, so one caller's filtered result is not served
  to another.
- Research SSE streams are no longer truncated by `HTTP_WRITE_TIMEOUT`. The
  handler clears its write deadline (`http.ResponseController`) and heartbeats
  every 15 s; the middleware wrappers expose `Unwrap` so deadline control works
  through the chain, and a failed heartbeat cancels the job.
- The access log records the matched route (`POST /search`) instead of
  `unmatched`, which also fixes the route label of every HTTP metric.
- Inbound `X-Request-ID` values are restricted to `A-Za-z0-9._:-` (≤128 chars);
  anything else is replaced with a UUIDv4 instead of being echoed into the logs.

### Tests

- 42 new tests across `internal/api`, `internal/usage` and `internal/cache`
  covering idempotent replay, billing periods, cached answers, research auth and
  ownership, rate-limit keying, SSE survival and request-tracing behaviour.

### Documentation

- README, ARCHITECTURE, DOCS and `docs/STATE.md` describe the new endpoints,
  headers, environment variables and failure modes; `.env.example` lists
  `IDEMPOTENCY_TTL`, `CREDIT_LIMIT_PERIOD` and `CREDIT_LIMIT_MONTHLY`.

### Build and release

- `scripts/release.sh` cross-compiles the server, MCP adapter and proxy relay for
  linux/darwin/windows on amd64 and arm64, stamps the tag as `main.buildVersion`
  and writes `checksums.txt`.
- `.github/workflows/release.yml` runs vet + tests, publishes the archives as a
  GitHub Release on any `v*` tag, then pushes `tavilyd`, `tavilyd-proxyrelay` and
  `tavilyd-mcp` images to GHCR for both architectures.
- `Dockerfile.mcp` serves the MCP adapter over streamable HTTP on :8090; CI builds
  all three images on every push so a broken Dockerfile fails before a tag.
- Every tool is also attached to the Release as a standalone binary
  (`tavilyd`, `tavilyd-mcp`, `tavilyd-proxyrelay` for each platform, `.exe` on
  Windows), covered by `checksums.txt` alongside the archives.
- CI now triggers on `release/v1` and on tags; previously it only ran on `main`,
  a branch this repository does not use.
- `RELEASING.md` documents the two separate jobs (replaying the tree onto the
  remote history without `--force`, and cutting a release).

---
