# Documentation

Start here. This page is the index for the project docs and a compact API
reference; deeper detail lives in the linked files.

| document | what it covers |
|---|---|
| [README.md](README.md) | what the project is, quick start, GPU setup, configuration, Tavily compatibility, troubleshooting |
| [ARCHITECTURE.md](ARCHITECTURE.md) | services, request lifecycle, concurrency, caching, security, design trade-offs |
| [BENCHMARKS.md](BENCHMARKS.md) | measured latency, 60/100-query quality evals, engine/proxy/reranker numbers, reproduction |
| [CONTRIBUTING.md](CONTRIBUTING.md) | development setup, tests, lint, PR checklist, adding config/engines |
| [MCP server](docs/mcp.md) | stdio + HTTP MCP tools, 7 tools, large-crawl human approval, Claude Code setup, working GIF, security |
| [MCP architecture](docs/mcp-architecture.md) | adapter topology, JSON-RPC lifecycle, tool map, failure modes |
| [Minimal setup](docs/minimal.md) | two-container BM25-only profile: quick start, auth, limits, health, 502 troubleshooting |
| [Upgrading](docs/UPGRADING.md) | safe upgrade for git/Compose installs, backups, tags, rollback and binary installs |
| [Search architecture](docs/search-architecture.md) | discovery, extraction, reranking, floors and budgets |
| [Semantic layer](docs/semantic-layer.md) | embedders, the local index, hybrid scoring and `findSimilar` |
| [Screenshot endpoint](docs/screenshot.md) | `POST /screenshot`: render modes, caching, error mapping, SSRF rules |
| [GPU architecture](docs/tavilyd-gpu-architecture.md) | GPU reranker sidecar, CDI, FP16, VRAM, fallback |
| [CPU architecture](docs/tavilyd-cpu-architecture.md) | CPU-only override, TEI batch limits, sizing |
| [docs/STATE.md](docs/STATE.md) | live deployment snapshot: every env var with defaults, current production config, known traps, ordered backlog |
| [LICENSE](LICENSE) | MIT |

## Base URL

Local Compose:

```
http://localhost:8080
```

The only published port is the API (`PUBLISH_PORT`, default `8080`). SearXNG,
Redis, Chromium, the relay and the reranker are internal-only.

## Authentication

```http
Authorization: Bearer <API_KEY>
```

`x-api-key: <API_KEY>` is accepted too (Exa clients use it). Legacy `api_key` in
the JSON body is also accepted. If `API_KEY` is unset, authentication is
disabled (a startup warning is logged). Keys are compared in constant time.

## API keys, RPM and credits

### v1: environment-backed keys

The v1 release uses one or more static keys from `.env`:

```bash
# generate a high-entropy key
openssl rand -hex 24

# .env
API_KEY=<key1>
# multiple keys: API_KEY=<key1>,<key2>,<key3>
```

Restart the API after changing `API_KEY`. To rotate without downtime:

1. append the new key: `API_KEY=<old>,<new>`
2. restart, move clients to the new key
3. remove the old key and restart again

Keys are sent as `Authorization: Bearer <key>` or `x-api-key: <key>`. They are
never written to logs. `API_KEY` is the *bootstrap* credential: it keeps working
forever, so the operator cannot lock themselves out by migrating. For everything
else there is the managed key API below.

### v2: managed keys (`ADMIN_KEY`)

Keys can also be issued at runtime, labelled, listed and revoked without a
restart. The feature is opt-in: set `ADMIN_KEY` (16+ characters), restart once,
and three administrative routes appear. Records live in the Redis named by
`REDIS_URL`, next to the usage counters they are billed into.

| Route | Purpose |
|---|---|
| `POST /keys` | issue a key, plaintext returned exactly once |
| `GET /keys` | list every record; never a secret |
| `DELETE /keys/{id}` | revoke a key, keeping its usage history |

Issue a key:

```bash
curl -sS -X POST http://localhost:8080/keys \
  -H "Authorization: Bearer $ADMIN_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"label":"acme-prod"}' | jq
# {
#   "id": "9f2c1a7d3b4e5f60",
#   "key": "tvly-8d41c0f7...",
#   "label": "acme-prod",
#   "created_at": "2026-12-26T18:04:11Z",
#   "note": "store this now: only its fingerprint is kept, so it cannot be shown again"
# }
```

A key can carry its own rate limit instead of the service-wide one, which is what
enterprise buyers ask for first:

```bash
curl -sS -X POST http://localhost:8080/keys \
  -H "Authorization: Bearer $ADMIN_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"label":"acme-batch","rate_limit_rps":2,"rate_limit_burst":2}' | jq
# {
#   "id": "4b1f0c8a9d2e6f31",
#   "key": "tvly-1f6a...",
#   "label": "acme-batch",
#   "created_at": "2026-12-26T18:07:52Z",
#   "rate_limit_rps": 2,
#   "rate_limit_burst": 2,
#   "note": "store this now: only its fingerprint is kept, so it cannot be shown again"
# }
```

Both fields are omitted when they are `0`, so seeing one in
`GET /keys` means that key is limited differently from the rest. The plaintext is
in that one response and nowhere else. The store keeps the
SHA-256 of the token, and the record id *is* that fingerprint (16 hex
characters), which makes the id safe to paste in a ticket. Losing the secret means
revoking the key and issuing another — there is no recovery path, by design.

```bash
# everything, newest first
curl -sS http://localhost:8080/keys -H "Authorization: Bearer $ADMIN_KEY" | jq

# revoke: the key stops working immediately on this replica, and after
# KEY_CACHE_TTL (default 30s) on any other replica
curl -sS -X DELETE http://localhost:8080/keys/9f2c1a7d3b4e5f60 \
  -H "Authorization: Bearer $ADMIN_KEY" | jq
```

| response | meaning |
|---|---|
| `401` | wrong or missing `ADMIN_KEY` |
| `404` | `ADMIN_KEY` unset (routes are not mounted) or unknown key id |
| `409` | `MAX_API_KEYS` reached; revoke something first |
| `503` | the key store cannot reach Redis |

Where the records live is a choice: `KEY_STORE=redis` (default) keeps them in the
cache next to the usage counters, which is correct for one node; `KEY_STORE=postgres`
with `POSTGRES_URL` keeps them in a table (`api_keys`, created on startup) so identity
survives a `FLUSHALL`, a cache replacement or a new instance. Everything above the
storage - the fingerprint ids, the one-time plaintext, the revocation rules - is
identical either way; verified by wiping Redis and watching the same key keep working.

Revocation works from any replica: `POST`, `GET` and `DELETE /keys` read Redis
before they act, so a key created on one instance can be revoked on another
immediately. If that read fails the route answers `503` instead of acting on stale
data, because a revoke that reports success while storage still holds a live key is
worse than an error. Authentication is the opposite trade-off: it reads a cached
snapshot so a Redis blip does not log every customer out.

`ADMIN_KEY` is administrative: it is rejected on `/search`, `/extract` and every
other billable route, so a leaked customer key and a leaked admin key are not the
same incident. Managed keys are billed and rate-limited exactly like environment
keys, because identity is the token itself. Validation is deliberately boring:
`label` is required and at most 64 characters, `credit_limit` is optional and
must be `>= 0`, `rate_limit_rps` is optional and must be within `0.1`–`1000`,
`rate_limit_burst` is optional, must be within `1`–`10000` and only makes sense
together with `rate_limit_rps`.

### How keys work

Every request passes through the auth middleware; the key is compared in
constant time and then used as the identity for its own token bucket and usage
counters. Health endpoints (`/health`, `/livez`, `/readyz`) do not require a
key. A missing/invalid key returns `401`.

### RPM / rate limit

Default per key:

| setting | default | meaning |
|---|---|---|
| `RATE_LIMIT_RPS` | `10` | sustained requests per second |
| `RATE_LIMIT_BURST` | `20` | burst bucket size |
| effective RPM | **600** | 10 rps × 60, sustained |

The bucket refills continuously; a short burst up to 20 is allowed. Exceeding
it returns `429 Too Many Requests` with `Retry-After` (seconds). Limits are
per **verified** key, not global: two valid keys get two independent buckets.
A missing, invalid or rotated `Authorization` header is bucketed per peer
address instead, so inventing keys does not create fresh quota. Raise
`RATE_LIMIT_RPS`/`RATE_LIMIT_BURST` in `.env` and restart to change them.

#### Per-key limits (`POST /keys`)

A managed key can be issued with a budget of its own, which then replaces the
service-wide one for that key and nothing else:

| `POST /keys` field | range | meaning |
|---|---|---|
| `rate_limit_rps` | `0.1`–`1000` | sustained requests per second for this key |
| `rate_limit_burst` | `1`–`10000` | burst bucket size; only with `rate_limit_rps` |

`0` or absent inherits `RATE_LIMIT_RPS`/`RATE_LIMIT_BURST`, so existing keys behave
exactly as before, and `rate_limit_rps` without `rate_limit_burst` keeps the
service-wide burst. Two keys never share a bucket, so one key at its limit cannot
spend another key's budget, and the refusal is the same `429` envelope with
`Retry-After`. The override is enforced even when `RATE_LIMIT_RPS=0` (service-wide
limiting off), which is how a deployment ships limits to one customer only.
Refusals are counted in `tavilyd_per_key_rate_limited_total`; that counter carries
no key label on purpose, since one series per key would grow with the customer list.

#### One bucket per deployment (`RATE_LIMIT_BACKEND=redis`)

The default bucket lives in the process, which is exact and free - and wrong as soon
as there are two replicas, because each one allows the configured rate on its own.
With a load balancer in front, a caller then gets `2 x RATE_LIMIT_RPS` and an
uneven share of them.

Set `RATE_LIMIT_BACKEND=redis` to keep the bucket in Redis instead. The algorithm is
the same token bucket (`x/time/rate` semantics): continuous refill, burst up to
`RATE_LIMIT_BURST`, `Retry-After` computed from the tokens actually left. What
changes is that every replica consults the same hash:

| behaviour | `local` | `redis` |
|---|---|---|
| limit per deployment | `rps x replicas` | `rps` |
| extra latency per request | none | one Redis round trip (sub-millisecond locally) |
| Redis outage | unaffected | requests are **allowed** and counted |

Two details are deliberate:

- **Fail open.** A rate limiter is a fairness mechanism; turning a Redis outage into
  a 429 storm is the wrong trade. Failures are counted in
  `tavilyd_rate_limit_fallback_total`, logged once per 30s, and remembered for a
  5s cooldown. Each `EVAL` also carries a 120ms deadline: measured against a dead
  port that is 126ms for the first request after a cooldown and 3ms for the rest,
  instead of 1.7s per request while the client's dial retries pile up.
- **Bucket expiry.** Each bucket expires once it would be full again (plus a minute),
  so Redis does not accumulate a key per credential that ever connected.

Verify a shared budget from one shell: with `RATE_LIMIT_BURST=3` and
`RATE_LIMIT_BACKEND=redis`, three requests can be spread across two replicas and the
fourth is refused by both.

### Concurrency cap on `/crawl` and `/map`

A rate limit bounds requests *per second*; it says nothing about how many are
running. Two crawls a second is a polite rate, and it is still a dozen crawls in
flight, each walking hundreds of pages and holding outbound sockets for the whole
request budget. Those two endpoints are the only ones that fan out, so they carry a
second budget:

| setting | default | meaning |
|---|---|---|
| `KEY_CRAWL_CONCURRENCY` | `2` | simultaneous `/crawl` + `/map` requests per caller; `0` disables |

The third request from the same key while two are running is refused **before**
any crawling happens:

```http
HTTP/1.1 429 Too Many Requests
Retry-After: 1
X-Concurrency-Limit: 2
X-Concurrency-In-Use: 2

{"detail":{"error":"Too many concurrent crawl/map requests for this key","request_id":"..."}}
```

It is a refusal, not a queue: a queue would just move the unbounded resource from
workers to memory, and a caller cannot tell a slow start from a stuck one.
`Retry-After` is what makes it actionable - one of the two in flight is very likely
to finish first.

The counter is **per process**, so with `N` replicas the effective ceiling is
`N x KEY_CRAWL_CONCURRENCY`. Moving it into Redis is the same piece of work as the
distributed rate limiter, and it is on the roadmap for that reason. The identity is
the same one the rate limiter uses: the verified key, or the peer address when
authentication is off, so dropping the `Authorization` header does not buy a fresh
budget.

### Credits

Credits are charged on **every** request (cache hits included) regardless of
`include_usage`; `include_usage: true` only adds the `usage` object to the
response.

| operation | credits |
|---|---|
| search `basic` / `fast` / `ultra-fast` | 1 |
| search `advanced` | 2 |
| extract `basic` | ceil(successful URLs / 5) |
| extract `advanced` | 2 × ceil(successful URLs / 5) |
| map / crawl | ceil(pages / 10) |
| research `mini` | 4 |
| research `pro` | 15 |

Failures are not charged for extract (only successful URLs count). Research
queues/jobs have their own per-key job cap (`RESEARCH_MAX_JOBS_PER_KEY`).

### Credit quota

`CREDIT_LIMIT` is the lifetime per-key cap; `0` (default) means unlimited.

```bash
CREDIT_LIMIT=1000
```

Billing periods are opt-in and need no cron job, because the monthly bucket is a
separate Redis hash that simply starts empty on the first of the month:

```bash
CREDIT_LIMIT_PERIOD=month   # all (default) | month
CREDIT_LIMIT_MONTHLY=200    # cap used while the window is monthly
```

A request that would cross the cap is rejected **before** search/extract work
with `402 Payment Required` and:

```
X-Credits-Limit: 1000
X-Credits-Used: 998
X-Credits-Remaining: 2
```

`429` is only for the per-second rate limit; `402` is for exhausted credits.
If Redis is unavailable the quota check fails open, so a cache outage cannot
take the API down.

### Per-key usage

```bash
curl -sS http://localhost:8080/usage -H "Authorization: Bearer $KEY" | jq
```

Returns `requests`, `searches`, `extracts`, `maps`, `crawls`, `research`,
`credits`, `tokens_in`, `tokens_out`, `last_used`, `rate_limit` and (when a
limit is configured) `credit_limit` / `credits_remaining`. Token counts are a
4-characters-per-token estimate for accounting, not tokenizer-exact.

Add a period to read a billing window instead of the lifetime total:

| Query | Window |
|---|---|
| `?period=all` (or none) | lifetime counters |
| `?period=month` | current calendar month, UTC |
| `?period=2026-11` | one explicit month |

Monthly responses also carry `period_start`, `period_end`, `quota_period` and
`quota_period_label`, so a client can tell which window `credit_limit` and
`credits_remaining` describe. Counters are written to both buckets in the same
Redis pipeline. An unknown selector is a `400`, never a silent fallback.

## `/search`

```bash
KEY=$(grep '^API_KEY=' .env | cut -d= -f2)

curl -sS -X POST http://localhost:8080/search \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -d '{
    "query": "kubernetes readiness probe",
    "search_depth": "basic",
    "max_results": 5,
    "topic": "general",
    "include_answer": true,
    "include_raw_content": false
  }' | python3 -m json.tool
```

Key fields:

| field | values / default |
|---|---|
| `query` | required string |
| `search_depth` | `basic` (default), `advanced`, `fast`, `ultra-fast` |
| `max_results` | 1–20, default 10 (`0` is a 400 — it used to return an empty list and poison the cache) |
| `topic` | `general`, `news`, `finance` |
| `time_range` | `day|week|month|year`, `d|w|m|y` |
| `include_domains` / `exclude_domains` | up to 300 / 150 |
| `include_answer` | bool or `basic`/`advanced`; grounded in the source titles, URLs and 1,200-character excerpts, cites sources as `[n]`, generated once per cached query under `LLM_ANSWER_TIMEOUT`, `null` + `X-Answer-Status: unavailable` when unavailable |
| `include_raw_content` | bool or `markdown`/`text` |
| `include_images` | supported; per-result `<img>` URLs plus top-level image results |
| `chunks_per_source` | 1–3, default 3 |
| `index_only` | answer from the local mini-index instead of discovery; empty is a normal `200`, `X-Search-Source: index` (or `disabled` when `INDEX_ENABLED=off`); never falls back — see [docs/index.md](docs/index.md) |
| `debug_ranking` | `true` adds `ranking_compare` (GPU vs BM25 top-3 on the same candidates) to the response; **requires** the admin credential and one extra GPU pass — see [Ranking comparison](#ranking-comparison-debug_ranking) |
| `days` | recency window in days; honoured for the **news** topic (see [`/news`](#news)), ignored otherwise |
| `session_id` | optional opaque client id, echoed as `session_id` and `X-Session-Id`; see [Session correlation](#session-correlation-session_id) |

Response shape:

```json
{
  "query": "kubernetes readiness probe",
  "answer": null,
  "images": [],
  "results": [
    {"title": "...", "url": "...", "content": "...", "score": 0.94, "raw_content": null}
  ],
  "response_time": 1.12,
  "request_id": "uuid"
}
```

Errors use the Tavily envelope `{"detail": {"error": "...", "request_id": "..."}}`
with `400`, `401`, `402`, `422`, `429`, `502` or `504`. The `request_id` is the
same value as the `X-Request-ID` header and the one in the server log, so a
client can quote it. Unknown request fields are ignored.

### Ranking provenance (`X-Rerank-*`)

Every `/search` and `/exa/search` response says which engine produced its scores,
so a client can tell "the GPU reranker answered" from "BM25 answered because the
GPU was down" without reading server logs. The values describe the scoring call of
that request; they are never a process-wide "last result", so two concurrent
searches cannot report each other's state.

| header | values | meaning |
|---|---|---|
| `X-Rerank-Engine` | `tei`, `bm25`, `none` | `tei`: the GPU cross-encoder ranked the passages. `bm25`: in-process lexical scoring. `none`: no ranking step ran (see the reasons below). |
| `X-Rerank-Degraded` | `true`, `false` | `true` when the response is not GPU-ranked although the pipeline intends to rank. `false` for a GPU ranking and for requests that ask for no reranking (`ultra-fast`). |
| `X-Rerank-Reason` | short code | present only when the ranking is not the GPU's; absent on a healthy `tei` response. |

| reason | engine | why |
|---|---|---|
| `tei_unavailable` | `bm25` | TEI failed: network error, non-200, timeout or an open circuit breaker. The search still answers. |
| `tei_disabled` | `bm25` | the deployment has no GPU reranker wired at all. |
| `fast_depth` | `bm25` | the caller asked for `search_depth: fast`, which is lexical by design. |
| `deadline` | `bm25` | too little of the request budget was left for a network round trip. |
| `no_extracted_pages` | `none` | no page survived extraction, so the results are discovery snippets with a constant score. |

`ultra-fast` deliberately reranks nothing and reports `none` / `false` with no
reason: nothing was skipped that the caller asked for. `debug_ranking` adds one
more code, `no_candidates`, which only appears inside `ranking_compare`.

```bash
curl -sS -D - -o /dev/null -X POST http://localhost:8080/search \
  -H "Authorization: Bearer $TAVILY_API_KEY" -H 'Content-Type: application/json' \
  -d '{"query":"kubernetes readiness probe"}' | grep -i '^x-rerank'
# X-Rerank-Engine: tei
# X-Rerank-Degraded: false
```

Notes:

- A cache hit reuses the provenance stored with the payload, so a cached response
  keeps saying `tei` instead of flipping to `none` because no scorer ran this
  time. A cache entry or snapshot captured by a release before these headers
  reports `none`.
- Streaming responses (`"stream": true`) write their status line before ranking
  runs, so they carry the same information in the `done` event as `rerank` instead
  of as headers.
- Replays (`search_depth: snapshot`) report the provenance of the date they were
  captured from.
- The headers are diagnostic: they never change the response body or the result
  order.

### Ranking comparison (`debug_ranking`)

`"debug_ranking": true` answers "would BM25 have ordered these pages differently?"
on the candidate passages this request actually scored. It is an operator tool:

- The request must carry the **admin credential** (`ADMIN_KEY`) as `X-API-Key` (or
  `Authorization: Bearer`). A customer key gets `403`, no credential gets `401`;
  `ADMIN_KEY` stays rejected on `/search` for every other request, as documented
  in [API keys](#api-keys-rpm-and-credits).
- It costs **one extra GPU pass** and is never part of a normal request. Debug
  requests do not read or write the search cache, so a cached answer can never
  carry a comparison and the comparison can never leak into a normal response.
- The returned `results` are exactly what the normal pipeline produced; only the
  diagnostic field is added.
- Not available with `snapshot_id` (a replay has no candidates to re-score) or
  `index_only` (the local index does not rerank): both are a `400`.

```bash
curl -sS -X POST http://localhost:8080/search \
  -H "X-API-Key: $ADMIN_KEY" -H 'Content-Type: application/json' \
  -d '{"query":"kubernetes readiness probe","max_results":3,"debug_ranking":true}' \
  | python3 -m json.tool
```

```json
{
  "query": "kubernetes readiness probe",
  "results": [{"title": "...", "url": "https://...", "content": "...", "score": 0.87}],
  "ranking_compare": {
    "gpu_top3":  [{"url": "https://a.example/probe", "score": 0.87},
                  {"url": "https://b.example/health", "score": 0.62}],
    "bm25_top3": [{"url": "https://b.example/health", "score": 0.31},
                  {"url": "https://a.example/probe", "score": 0.28}],
    "overlap": 2
  },
  "response_time": 1.24,
  "request_id": "..."
}
```

- `gpu_top3` / `bm25_top3` are the top three **documents** by that backend's score
  for its best captured passage (a page contributes several passages; only its
  best counts). Numbers are on each backend's own 0–1 scale, so compare the order
  and the overlap, not the magnitudes.
- `overlap` is how many URLs both lists share. `3` with different orders means
  both rankers found the same pages in a different sequence; fewer than 3 means
  they disagree about which pages belong on top.
- `reason` appears only when the GPU leg could not run (`tei_unavailable`,
  `tei_disabled`, `deadline`, `no_candidates`). It uses the same short codes as
  `X-Rerank-Reason`, but they describe the debug pass: a comparison can fail on
  budget while the response itself was GPU-ranked, and the headers say so.
  `gpu_top3` is then an empty array and `bm25_top3` is still filled, so a client
  can always parse both.
- The field is omitted from every response that did not ask for it, and it is not
  part of the cached payload.

### Streaming results

Set `"stream": true` on `POST /search` to receive progress as server-sent events
instead of one JSON body. The pipeline is unchanged; the stages are simply visible:

| Event | Payload | When |
|---|---|---|
| `meta` | `request_id`, `query` | immediately |
| `stage` | `stage:"discovery"`, `elapsed_ms`, `results[]` | engines answered, pages not fetched yet |
| `stage` | `stage:"results"`, `elapsed_ms`, `results[]`, `partial` | extraction and reranking finished |
| `answer` | `answer` or `status:"unavailable"` | only when `include_answer` is set |
| `done` | `response` (the normal JSON body), `timing`, `cached`, `credits`, `rerank` (the `X-Rerank-*` values) | last event |
| `error` | `error`, `request_id` | after headers, when the search fails |

```bash
curl -N -s -X POST http://localhost:8080/search   -H "Authorization: Bearer $TAVILY_API_KEY"   -H 'Content-Type: application/json'   -d '{"query":"kubernetes readiness probe","max_results":5,"stream":true}'
```

Notes:

- The first `stage` carries engine snippets, so a client can render something before
  extraction finishes. Its scores are the engine's, not the reranked ones.
- A cache hit skips `discovery` and sends `results` with `cached: true`.
- `stream` is not part of the cache key: a streamed search and a JSON search of the
  same query share one cache entry.
- `EventSource` cannot POST a body; use `fetch` with a streaming reader, or a client
  library that supports POST over SSE.
- Billing is identical to the JSON path (one credit, two for `advanced`).
- A stream cannot carry the `X-Rerank-*` headers (its status line is written
  before ranking runs), so the `done` event carries the same object as `rerank`,
  and a `debug_ranking` stream carries `ranking_compare` inside `response`.

## `/news`

```bash
curl -sS -X POST http://localhost:8080/news \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -d '{"query": "central bank decision", "max_results": 5, "days": 3}' | python3 -m json.tool
```

`POST /news` is `POST /search` with the news intent. It is the same handler, so
everything `/search` documents above applies unchanged: the same authentication,
the same body fields, the same validation, the same cache, the same credit
accounting, `stream: true`, `search_depth: snapshot`, `index_only`, the
`X-Rerank-*` headers — and the same **`SearchResponse`** object, described once in
this document rather than twice.

Three things are different, and only these three:

| | `/search` | `/news` |
|---|---|---|
| provider query | `categories=general` unless `topic` says otherwise | `categories=news` **always**, whatever `topic` the body carries |
| `include_published_date` | as sent | always on (Tavily documents it as automatically enabled for the news topic; the pipeline attaches the date for that topic anyway, and the flag now says so in the normalized request) |
| `days` | ignored | rounds **up** to the smallest `time_range` that contains the window: 1 → `day`, 2–7 → `week`, 8–31 → `month`, 32–365 → `year`; more than a year sends no `time_range` at all rather than narrowing the window |

`days` is bounded to 1–3650 on the news topic (`400` otherwise). An explicit
`time_range`, `start_date` or `end_date` always wins over `days`, and a window
longer than a year is left unbounded instead of being rounded down to `year`,
which would silently drop most of it.

Because the news intent is part of the normalized request, these two calls are the
same cache entry, and the second one is answered from the payload the first one
filled:

```bash
curl -sS -X POST localhost:8080/news   -d '{"query":"central bank decision","max_results":5}'
curl -sS -X POST localhost:8080/search -d '{"query":"central bank decision","max_results":5,"topic":"news"}'
```

The news topic is also what makes the published date appear in each result, so a
news result is sortable by recency without a second request.

## `/images`

```bash
curl -sS -X POST http://localhost:8080/images \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -d '{"queries": ["kubernetes logo", "go gopher"], "max_images": 5, "days": 30}' | python3 -m json.tool
```

`POST /images` is a dedicated image search: it asks SearXNG's image engines
directly (`categories=images`), one request per query, and returns the images
themselves rather than the pictures that happen to sit on a web result's page.
That is the difference from `include_images` on `/search`, which decorates an
extraction with the `<img>` tags it found; `/images` answers "what images exist
for this query" with real files, sizes and formats.

| field | rules |
|---|---|
| `queries` | required. 1–10 non-empty strings, each at most 512 characters. A bare string is accepted as a one-element array. Answered in the order sent, one block per entry — a repeated query is not collapsed, because it was asked twice |
| `max_images` | images per query, 1–20, default 5. Applied after deduplication, so a query fills its quota with distinct images |
| `time_range` | `day`, `week`, `month`, `year` (the aliases `d`/`w`/`m`/`y` are accepted and normalized) |
| `days` | 1–3650, mapped onto `time_range` by the same helper `/news` uses: 1 → `day`, 2–7 → `week`, 8–31 → `month`, 32–365 → `year`, and more than a year sends no `time_range` at all. An explicit `time_range` wins |
| `session_id` | optional opaque run id, body or `X-Session-Id` header; echoed as `session_id` and `X-Session-Id` (see [Session correlation](#session-correlation-session_id)) |
| `safe_search`, `language` | not part of this request: the instance's own defaults are used, which is the point of self-hosting the engine |

```json
{
  "queries": [
    {
      "query": "kubernetes logo",
      "status": "success",
      "images": [
        {
          "url": "https://upload.wikimedia.org/wikipedia/commons/6/67/Kubernetes_logo.svg",
          "thumbnail": "https://encrypted-tbn0.gstatic.com/images?q=tbn:...",
          "title": "File:Kubernetes logo.svg - Wikimedia Commons",
          "source_url": "https://commons.wikimedia.org/wiki/File:Kubernetes_logo.svg",
          "source": "wikimedia.org",
          "width": 1024,
          "height": 181,
          "format": "SVG"
        }
      ],
      "error": null
    },
    {
      "query": "go gopher",
      "status": "timeout",
      "images": [],
      "error": "request timed out"
    }
  ],
  "count": 1,
  "request_id": "3f6d0e2a9c1b4a7e8d5f",
  "response_time": 0.842,
  "session_id": "run-2026-01-02:node-7"
}
```

How a SearXNG image row becomes an image:

| SearXNG field | response field |
|---|---|
| `img_src` | `url` — the image. **Never empty**: a row without one is dropped |
| `thumbnail_src` | `thumbnail` |
| `url` | `source_url` — the page that shows the image |
| `source` | `source` |
| `img_format` | `format`, upper-cased with the MIME prefix and parameters removed: `image/png` → `PNG`, `svg+xml` → `SVG` |
| `resolution` | `width`/`height`, parsed from `3840×2160`, `3840x2160` and `481 x 206` alike. Unknown, unparseable or zero sizes are **omitted**, never sent as `0` |

Rules the handler enforces:

- **One request per query, four at a time.** Ten queries arrive at SearXNG as at
  most four simultaneous requests, so a fan-out cannot look like a burst. A query
  is asked exactly once unless the client's existing transient-failure retry
  fires, which is the same policy `/search` uses. Each query has its own budget
  (8 s, or what is left of the request deadline, whichever is shorter), so one
  slow engine cannot hold the whole call.
- **No `SEARCH_ENGINES` list.** That list is a general-web set; intersecting it
  with `categories=images` can empty the answer on an instance whose image
  engines are configured, so SearXNG picks for this category — the same reasoning
  `/news` applies to `categories=news`.
- **Deduplicated per query on the image URL**, first occurrence wins, so the order
  stays the engines' own. The same binary routinely comes back from several
  engines at once.
- **Per-query statuses.** `success` means the engine answered, even with zero
  images; `failed` means it refused or broke; `timeout` means the budget expired.
  One failed query never cancels its siblings: a ten-query call with one broken
  query is a `200` with nine blocks of images and one `failed` block carrying the
  reason.
- **`502` only when every query failed for a reason other than a timeout**, in the
  API's normal error envelope (`{"detail":{"error":...,"request_id":...}}`). A
  timeout is a per-query outcome, so a call where every query timed out is still
  a `200` with `timeout` blocks.
- **URLs, not bytes.** The handler never fetches the image. Returning bytes would
  make the API a proxy for arbitrary third-party URLs, which is exactly what the
  SSRF guard on `/extract` exists to prevent; a client that wants pixels fetches
  them itself.
- **No reranking and no cache.** Image results carry no snippet to score, so the
  extract → chunk → cross-encoder pipeline has nothing to work with, and the
  order is the engines' own. The response is also not cached: the engines' image
  results move faster than the page cache they would share.
- **Billing**: one credit per request whatever the query count, and
  `CREDIT_LIMIT`/`GET /usage` account for it like any other call. `Idempotency-Key`
  replays the stored response without a second charge.

## Session correlation (`session_id`)

`session_id` is an optional opaque string a client attaches to a request so it can
group the server's answers into its own run: one agent trajectory, one tenant, one
audit trail. It is metadata, not a request parameter.

```bash
curl -sS -i -X POST localhost:8080/news \
  -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -H 'X-Session-Id: run-2026-01-02:node-7' \
  -d '{"query":"central bank decision","max_results":3}'
```

```
X-Session-Id: run-2026-01-02:node-7
...
{"query":"central bank decision", ..., "session_id":"run-2026-01-02:node-7", ...}
```

| where | how it is accepted | how it comes back |
|---|---|---|
| `POST /search`, `POST /news`, `POST /images` | `session_id` in the body, or the `X-Session-Id` request header | body `session_id` + `X-Session-Id` header |
| `POST /crawl`, `POST /map` | same | body `session_id` + `X-Session-Id` header |
| `POST /research` | same | body `session_id` + `X-Session-Id` header, and stored on the job |
| `GET /research/{request_id}` | — | the stored `session_id` + `X-Session-Id` header, minutes after the create |
| `POST /feedback` | `session_id` (the value you sent here) | — |

Rules:

- **Opaque**: up to 128 characters from `[A-Za-z0-9._:-]`. Control characters,
  whitespace, other punctuation and non-ASCII bytes are a `400`, because the value
  is echoed into a response header and, for an operator who chooses to, a log line.
- **No personal data**: a value with no letter at all (`4155550123`, `4111111111111111`,
  `123-45-6789`, `10.0.0.1`) or one containing nine or more consecutive digits
  (`user-4155550123`) is refused with `400`. A session id is a handle for a run, not
  a place to park a phone number or an account id.
- **One value per request**: body and header may both be sent, but they must agree;
  two different values are a `400` instead of a silent choice.
- **Never forwarded**: the discovery query is built from the validated search
  parameters, so the session id cannot reach SearXNG, the reranker, the LLM prompt
  or a cache key.
- **No effect on results**: it is not part of the search cache key (two identical
  queries that differ only in `session_id` share one cached payload and one credit),
  and it never changes ranking, ordering or the credit cost. A cache hit echoes the
  session of the request that read it, not the one that filled the entry.
- **Replayed faithfully**: an `Idempotency-Key` retry replays `X-Session-Id` along
  with the rest of the response.
- An absent session id leaves the `session_id` field out of the JSON body and the
  header unset, so a client that never sends one sees no change.

Tavily's own `/feedback` endpoint documents `X-Session-Id` as the header carrying
the value it calls `session_id`, so a client that already sends it needs no change
here, and the same string can attach feedback to a whole session. We accept the
body field as well, because a JSON-only client should not have to set a header to
be joinable.

## Local index (`INDEX_ENABLED`)

An opt-in BM25 index over pages you seed, for repeated questions that should not
leave the box. It answers `POST /search` with `"index_only": true`; it never
crawls, discovers or falls back to the public engines. Full detail:
[docs/index.md](docs/index.md).

```bash
# .env
INDEX_ENABLED=on
INDEX_PATH=/data/index.gob   # required when on; created on the first seed
INDEX_MAX_PAGES=50000        # 100-1000000, oldest fetch evicted first
ADMIN_KEY=...                # required to seed: the writing routes are admin-only
```

| Route | What it does |
|---|---|
| `POST /index` | `{"urls":[...]}` — 1–20 absolute URLs, fetched with the `/extract` pipeline (+ SSRF guard) |
| `GET /index/stats` | `{docs, terms, domains, bytes, path}`; no credential, counts only |
| `DELETE /index?url=...` | forget one page; `204`, or `404` when it is not indexed |

```bash
# seed: 201 with {"indexed":2,"failed":[]}; per-URL failures land in failed[]
curl -sS -X POST http://localhost:8080/index \
  -H "Authorization: Bearer $ADMIN_KEY" -H 'Content-Type: application/json' \
  -d '{"urls":["https://kubernetes.io/docs/concepts/workloads/pods/probes/"]}'

# answer locally: no SearXNG call, X-Search-Source: index
curl -sS -X POST http://localhost:8080/search \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"query":"readiness probe failureThreshold","index_only":true}'
```

Notes:

- `201` means the pages are searchable **and** the gob file was written (temp
  file + rename). Shutdown saves once more; a corrupt or version-mismatched file
  logs a warning and starts empty instead of failing startup.
- Each page contributes 8,000 characters of cleaned text; `content` in an
  `index_only` result is the first ~600 characters. `score` is raw BM25, not the
  discovery path's 0–1 relevance.
- `include_domains`, `exclude_domains`, `time_range` and `topic` do not filter the
  local corpus. `stream` and `search_depth: snapshot` are `400` with
  `index_only`. Auth, quota, validation and credits are unchanged.
- One process per file: the corpus is per replica, not shared storage. The
  default compose `api` container is read-only, so it needs a volume for
  `INDEX_PATH`.

## Exa-compatible facade

`/exa/search` and `/exa/contents` accept Exa's request shapes and return Exa's
response envelope on top of the local pipeline. Auth accepts `x-api-key` or
`Authorization: Bearer`. Use `base_url="http://localhost:8080/exa"` with the Exa
SDK (replace with your deployment URL), or call the paths directly. This is our index, not Exa's paid neural API:
`costDollars.total` is always 0, and `summary` is accepted but not synthesized.

```bash
curl -sS -X POST http://localhost:8080/exa/search \
  -H 'Content-Type: application/json' \
  -H "x-api-key: <API_KEY>" \
  -d '{"query":"kubernetes readiness probe","type":"auto","numResults":3,"contents":{"highlights":true}}'
```

```bash
curl -sS -X POST http://localhost:8080/exa/contents \
  -H 'Content-Type: application/json' \
  -H "x-api-key: <API_KEY>" \
  -d '{"ids":["https://en.wikipedia.org/wiki/Kubernetes"],"text":true,"highlights":true}'
```

```bash
curl -sS -X POST http://localhost:8080/exa/findSimilar \r
  -H 'Content-Type: application/json' \r
  -H "x-api-key: <API_KEY>" \r
  -d '{"url":"https://en.wikipedia.org/wiki/Kubernetes","numResults":5}'
```

- `numResults` is clamped to the local maximum of 20; no pagination.
- `type: neural|auto|deep` also ranks by embedding similarity: candidates get a
  `semantic_score`, every result carries the blended `score` (0..1) the order is
  built from, the response reports `resolvedSearchType` (`neural` or `keyword`)
  and `SEMANTIC_WEIGHT` decides how much of the blended score comes from
  embeddings. `lite`/`fast` stay keyword-only. See
  [docs/semantic-layer.md](docs/semantic-layer.md).
- `POST /exa/findSimilar` takes `{"url"}` or `{"query"}` plus optional
  `numResults` (1-25, default 10) and returns neighbours from pages this replica
  fetched through `/extract` or `/exa/contents`. An URL that was never fetched is
  `404 url not indexed yet; call /exa/contents first` - neighbours are never
  invented. The index lives in memory by default; `VECTOR_STORE=file` plus
  `VECTOR_PATH` keeps it across a restart, still per replica. See
  [docs/semantic-layer.md](docs/semantic-layer.md).
- Search types: `lite` → fast, `deep`/`deep-lite` → advanced, otherwise basic.
- `/exa/search` gets an 8 s deadline (per-result images stay enabled); Tavily
  endpoints keep the 6 s budget.
- `type` maps to local depth: `lite` → fast, `deep`/`deep-lite` → advanced,
  otherwise basic.
- `costDollars.total` is always 0: this is our index, not Exa's paid API.
- `summary` is accepted but not synthesized; `text`/`highlights` are returned
  when requested. `contents` failures appear under `statuses`.

## `/extract`

```bash
curl -sS -X POST http://localhost:8080/extract \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -d '{"urls":["https://kubernetes.io/docs/concepts/workloads/pods/probes/"]}' \
  | python3 -m json.tool
```

`urls` accepts a string or list (max 20), `extract_depth` is `basic|advanced`,
`format` is `markdown|text|json`, and `query`/`chunks_per_source` rerank chunks.
Response: `results[]` with `url`, `raw_content`, `images`, `failed_results[]`,
`response_time`, `request_id`.

### PDFs

A URL that answers with a PDF is parsed instead of being run through readability,
at either depth and in every `format`. Detection is the response `Content-Type`
(`application/pdf`), or the `%PDF-` signature when the server labels the file
`application/octet-stream` or sends no type at all. A `.pdf` URL that returns HTML -
an error page, a login wall - stays on the HTML path, and other binaries are still
refused as unsupported.

```bash
curl -sS -X POST http://localhost:8080/extract \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -d '{"urls":["https://example.com/annual-report.pdf"]}' | python3 -m json.tool
```

- `raw_content` is the document text with a `## Page N` heading per page, so a
  chunker and a reader can both tell where a paragraph came from. `format: "text"`
  returns the same text without the headings, and a one-page document gets no
  heading at all.
- The title (used by `/crawl` and `/search` results) is the PDF's `/Info /Title`
  when the producer set one, otherwise the first non-empty line of the text.
- `PDF_MAX_PAGES` (default `200`, `0` reads every page up to the parser's own
  5000-page ceiling) stops the read: the pages that were read are still returned,
  so a 900-page report answers with the first 200 rather than an error.
- `PDF_MAX_BYTES` (default `20M`, range `1M`-`100M`) caps one document. The fetch
  tier's `FETCH_MAX_BYTES` (default `5M`) applies first, so raise both if you expect
  large reports.
- `PDF_ENABLED=off` refuses PDFs with an unsupported-type error and leaves the rest
  of extraction untouched. The limits are still validated at startup either way.
- Extracted text is cached in the page cache like any other page. A parse failure
  is not: it goes to the negative cache and costs one request per
  `NEGATIVE_CACHE_TTL`, never a `200` with empty content.
- A document with no text layer - a scan - is reported as
  `pdf has no extractable text` in `failed_results[]`. Only the text layer is
  extracted: images, table structure and form fields are not reconstructed, and a
  password-protected file fails with a clear error instead of a partial answer.

### Structured extraction (`format: "json"`)

Send a small JSON Schema and every URL comes back as one object shaped by it:

```bash
curl -sS -X POST http://localhost:8080/extract \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -d '{
    "urls": ["https://example.com/pricing"],
    "format": "json",
    "extract_prompt": "monthly prices in USD only",
    "json_schema": {
      "type": "object",
      "properties": {
        "product":  {"type": "string"},
        "price":    {"type": "number"},
        "currency": {"type": "string", "enum": ["USD", "EUR"]},
        "features": {"type": "array", "items": {"type": "string"}},
        "title":    {"type": "string"},
        "url":      {"type": "string"}
      },
      "required": ["product", "price"]
    }
  }' | python3 -m json.tool
```

```json
{
  "results": [
    {
      "url": "https://example.com/pricing",
      "raw_content": "…the same Markdown as format=markdown…",
      "json": {
        "product": "Pro",
        "price": 49,
        "currency": "USD",
        "features": ["SSO", "audit log"],
        "title": "Pricing",
        "url": "https://example.com/pricing"
      }
    }
  ],
  "failed_results": [],
  "response_time": 0.401,
  "request_id": "3f2a…"
}
```

`json` is **additive**: `url` and `raw_content` keep their meaning, so a caller can
keep the markdown as grounding. Every property in the schema is present in the
object - a value the page does not state is `null`, so "absent" never has to be
guessed. A URL that fails stays in `failed_results[]` with its error and carries no
`json`. Sending `json_schema` without `format` implies `format: "json"`; sending it
with `format: "markdown"` is ignored, like every unknown field.

The schema subset is deliberately small and everything outside it is a `400`:

| Rule | Accepted |
|---|---|
| root | `"type": "object"` with at least one property |
| property types | `string`, `number`, `integer`, `boolean`, `object`, `array` |
| nesting | one level: object members and `array.items` |
| keywords | `type`, `properties`, `required`, `items`, `enum` (`description`/`title` are ignored decoration) |
| refused | `oneOf`, `anyOf`, `allOf`, `$ref`, `$defs`, `not`, `patternProperties`, `dependentSchemas`, union types (`["string","null"]`) |
| size | at most 32 properties and 8 KB serialized |
| `extract_prompt` | optional instruction, truncated at 2000 characters |

`X-Extract-Mode` says which path produced the objects (only sent for `format: "json"`):

| Header | Meaning |
|---|---|
| `llm` | every `json` object came from the model |
| `deterministic` | at least one object came from the local field table: no model configured, `EXTRACT_LLM=off`, or the model call failed |

#### LLM path

Used when `LLM_BASE_URL` and `LLM_API_KEY` are set and `EXTRACT_LLM=on` (default;
`LLM_BASE_URL` no longer requires `RESEARCH_ENABLED`). The prompt carries the
schema, the page Markdown (truncated to 12 000 characters) and `extract_prompt`;
the model is asked for JSON only and its answer is validated against the schema
(types, `required`, `enum`) with unknown keys dropped. One retry follows an
invalid answer, then the deterministic table takes over - a caller never gets a
`500` because the model was down.

Env vars: `EXTRACT_LLM` (`on|off`), `EXTRACT_LLM_TIMEOUT` (default `20s`, one call;
the request timeout still applies), `LLM_BASE_URL`, `LLM_API_KEY`, `LLM_MODEL`, and
`LLM_MAX_CONCURRENCY`, which bounds structured extraction and research together.

#### Deterministic path

Runs without any external service, so structured extraction works offline and in
air-gapped deployments. Property names are matched with case and separators
ignored (`published_date`, `publishedDate` and `Published Date` are one field):

| Property (aliases) | Filled from |
|---|---|
| `title`, `headline` | `<title>`, `og:title` or `h1` |
| `url`, `link`, `source_url` | the requested URL |
| `description`, `excerpt`, `meta_description` | meta description or the readability excerpt |
| `author`, `byline` | meta author or JSON-LD author |
| `published_date`, `date`, `publication_date` | `article:published_time`, JSON-LD `datePublished`, `<time datetime>` |
| `language`, `lang`, `locale` | `<html lang>`, `content-language`, `og:locale` |
| `site_name`, `site` | `og:site_name` |
| `word_count`, `words` | whitespace words in the readable text |
| `links`, `urls`, `hrefs` (array of strings) | absolute hrefs from the page, deduplicated, max 20 |
| `summary`, `abstract` | first ~240 characters of the readable text |
| anything else | `null` |

A value the declared type cannot hold is also `null`: asking for `title` as an
`integer` returns `null` instead of a coerced string, and a value outside a declared
`enum` is dropped rather than sent.

## `/screenshot`

Render one URL in Chromium and get a PNG back. This is the picture the other
endpoints cannot give you: a page whose layout is the answer.

```bash
curl -sS -X POST http://localhost:8080/screenshot \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -o page.png \
  -d '{"url": "https://example.com/pricing", "full_page": true, "width": 1280}'
```

`url` is required (http/https), `full_page` defaults to `false` and `width` defaults
to `1280` (320–1920; a viewport capture is 900 CSS pixels tall). The response is
`image/png` with `Content-Length` and `X-Screenshot-URL`; the PNG is cached for
`SCREENSHOT_TTL` (10m) under url + `full_page` + `width`, and a hit adds
`X-Screenshot-Cached: true` with byte-identical content.

- `BROWSER_URL` is required. Without it, or with `SCREENSHOT_ENABLED=off`, the
  endpoint answers `503` instead of disappearing.
- `SCREENSHOT_TIMEOUT` (20s, 5s–60s) covers DNS, navigation and capture; raise
  `HTTP_WRITE_TIMEOUT` above it if you raise it.
- `SCREENSHOT_MAX_BYTES` (8M, 64K–16M) drops an oversized capture with `502` rather
  than truncating it: half a PNG is not an image.
- Errors keep the JSON envelope: `400` invalid URL, bad width or a blocked address
  (a redirect hop included), `502` the browser failed, `503` not configured.
- SSRF is the extractor's guard, unchanged: the URL is validated before the tab
  exists and every document navigation afterwards. Images, fonts and media are
  loaded, unlike in extraction, because a screenshot with its images blocked is a
  picture of a blank page.

Full detail, including the security rules and the limitations:
[docs/screenshot.md](docs/screenshot.md).

## Snapshots

A snapshot freezes a search result and its pages to a UTC date, for leakage-free
evals, RL rollouts and backtesting. It is a capture, not a second web index.

```json
{"query": "kubernetes readiness probe", "search_depth": "snapshot", "snapshot_id": "20261229"}
```

- Every successful live search is also written under `snap:<YYYYMMDD>:<key>` for
  `SNAPSHOT_TTL` (30 days). The date is the day the search ran.
- A snapshot request reads only that entry: no discovery, no fetch, no live page.
  The response echoes `snapshot_id` and carries `X-Snapshot`.
- A date with no capture is `404 snapshot <id> has no entry for this query`, with
  the hint to run the query on that date. It never silently substitutes live data.
- `search_depth: "snapshot"` and `snapshot_id` go together; sending one without the
  other is a `400`, and `stream` is refused with snapshots because a replay is
  already complete.
- Extraction uses `extract_depth: "snapshot"` with the same `snapshot_id`. It is
  cache-only and date-bounded: a page fetched after that day counts as absent and
  lands in `failed_results`.

Limitations, stated plainly: a snapshot only contains queries that were run while
capture was on. It is not a global index freeze, and the capture key ignores depth
(other parameters must match).

### Snapshot UIDs (audit trail)

A date names a *slot*, not a capture: run the same query three times on the 29th and
all three wrote the same key, so the first two payloads are gone. Anything that has
to cite a capture - a compliance log, an eval's provenance record, a customer
dispute - needs an identifier for the bytes that were served. Every capture
therefore mints one:

```
snap_<YYYYMMDD>T<hhmmss>_<16 hex>          snap_20261229T100412_9f2c1a7d3b4e5f60
```

- 64 bits of `crypto/rand`. Two captures of the same query on the same day get two
  different UIDs even though they share a date, and a collision is checked before
  the record is written. The timestamp prefix is only there so a human can sort a
  list of UIDs by eye; ordering is always decided by `captured_at`.
- The search response carries it as `snapshot_uid` and as `X-Snapshot-UID`, for a
  capture and for a replay. A replay names the **newest** capture for that date and
  parameter set, deterministically (same answer from every replica that can read the
  record, `captured_at` first and the UID as the tie-break).
- No UID is minted when no capture happened: a search-cache hit, `?nocache=1`, a
  partial payload (`X-Partial-Results: true`) and a streamed search all answer
  without one. A replay of a capture made before this feature answers without one
  too - the date key still works, unchanged, and nothing has to be migrated.
- Three entries are written per capture, all under `SNAPSHOT_TTL` so they expire
  together: `snap:<date>:<params hash>` (the payload, as before),
  `snapuid:<uid>` (the audit record) and `snapidx:<date>:<params hash>` (that day's
  captures, newest last, capped at 32 refs).

Read the provenance of one capture - metadata only, never results:

```bash
curl -sS http://localhost:8080/snapshots/snap_20261229T100412_9f2c1a7d3b4e5f60 \
  -H "Authorization: Bearer $API_KEY" | jq
# {
#   "snapshot_uid": "snap_20261229T100412_9f2c1a7d3b4e5f60",
#   "snapshot_id": "20261229",
#   "query": "kubernetes readiness probe",
#   "captured_at": "2026-12-29T10:04:12.318Z",
#   "expires_at": "2027-01-28T10:04:12.318Z",
#   "cache_key": "snap:20261229:srch:9b1f...",
#   "params_hash": "srch:9b1f..."
# }
```

- `GET /snapshots/{uid}` needs the same credential as the replay and costs no
  credits. Unknown, expired and malformed UIDs are all `404 Snapshot not found`,
  as is a UID captured by another key: a probe cannot tell "exists but not yours"
  from "does not exist". `captured_at`/`expires_at` are UTC and `expires_at` is
  exactly `captured_at + SNAPSHOT_TTL`.
- Two captures of the same query can be compared by `params_hash`: equal means the
  parameters matched and only the payload changed.

Scope and known limits:

- **Search only.** `extract_depth: "snapshot"` is a date-bounded *view* of the page
  cache, not a captured record, so it has no UID to mint. Numbers of the form
  `snap_...` in an audit trail always refer to a captured search.
- The payload stays shared across keys, as it always was: two keys replaying the
  same query on the same date see the same bytes, and a replay names the capture
  those bytes came from. The *metadata* is scoped to the key that captured it, so a
  UID returned by another key's replay answers `404` here. That is deliberate: the
  payload was always shared, the audit record was never anyone else's to read.
- The per-day index is updated by a read-modify-write guarded by a process-local
  lock. Two replicas capturing the same query in the same instant can lose one index
  line (never the audit record: `snapuid:<uid>` is written independently and stays
  readable by UID). With one replica - the default deployment - the index is exact.

## PII and prompt-injection guardrails

A search API is an egress channel, so a query is checked before it leaves the box.

- `PII_BLOCK` (default `on`) refuses `POST /search` queries, `/extract` query text
  and `/research` input that contain an email, phone number, Luhn-valid card, SSN or
  IBAN: `400 Query blocked: PII detected (type: EMAIL)`, with `X-PII-Detected`
  naming the type. The value itself is never logged or echoed.
- `INJECTION_SCAN` (default `on`) labels fetched or extracted content that tries to
  steer a model (`ignore previous instructions`, prompt-reveal, exfiltration,
  invisible characters) with an `injection` object: `{"score": 0.7, "matches":
  ["ignore-previous"]}`. Zero-width characters are removed from the returned text.
- `INJECTION_BLOCK` (default `off`) drops flagged results instead: search results
  are omitted, extraction URLs move to `failed_results` with
  `blocked: prompt injection (...)`.

Both scanners are heuristics: they catch the shapes a person types and the common
instruction patterns, not every possible payload. The trade-off is deliberate - a
false positive costs one rewritten query, a false negative ships data out.

## Proxy rotation

Extraction can leave through a proxy pool instead of the box's own address. The
engine is off by default; when it is on, a failed pool never fails a request - it
degrades to a direct connection.

| `PROXY_MODE` | What it means |
|---|---|
| `off` (default) | every request goes direct |
| `rotating` | one gateway endpoint (`PROXY_ENDPOINT`); sticky sessions via `PROXY_STICKY_TEMPLATE`, TLS verification relaxed only by `PROXY_TLS_INSECURE` |
| `list` | `PROXY_LIST_FILE` with one proxy URL per line (`http(s)://` or `socks5://`, `#` comments), watched and hot-reloaded on change |

`PROXY_POLICY` decides when a proxy is used:

| Policy | Behaviour |
|---|---|
| `direct_first` (default) | direct; the pool is used only for hosts that have blocked direct before (failure memory) or after the single retry |
| `proxy_first` | proxy when the pool is healthy, direct otherwise |
| `always` | every extraction routed through the pool; a host rule can still force direct |

Host rules are a small file (`PROXY_HOST_RULES`), either `host: direct|proxy`
lines with `#` comments or a JSON object of the same pairs. The first exact host
match wins:

```yaml
# docs hosts are fast and friendly; keep them direct
docs.python.org: direct
go.dev: direct
# these block datacenter addresses
google.com: proxy
```

Rules match the exact host name (lowercased, trailing dot stripped). A direct
request that comes back blocked is retried once through the pool
(`PROXY_MAX_RETRIES`, 0-3), and the host is remembered for
`PROXY_HOST_MEMORY_TTL` so the next attempt starts on the working route.

| Env | Default | Notes |
|---|---|---|
| `PROXY_ENDPOINT` | - | required for `rotating`; `http(s)://` or `socks5://` with credentials in the URL |
| `PROXY_STICKY_TEMPLATE` | - | per-key session template for gateways that rotate by username |
| `PROXY_LIST_FILE` | - | required for `list`; file watcher reloads it without a restart |
| `PROXY_CONNECT_TIMEOUT` | `2s` | dial timeout; the request deadline still wins |
| `PROXY_FETCH_TIMEOUT_EXTRA` | `1s` | headroom added to the fetch deadline when proxying |
| `PROXY_MAX_RETRIES` | `1` | direct-to-proxy retries, clamped to 3, never a loop |
| `PROXY_MAX_CONNS_PER_PROXY` | `64` | per-entry connection cap; the pool does not melt a single upstream |
| `PROXY_TLS_INSECURE` | `false` | skip verification for a self-signed gateway; never for the target site |
| `PROXY_SEARXNG` | `off` | also route discovery through the pool (`SEARXNG_PROXY_URL` points at the proxied instance) |

The Chromium tier cannot use `HTTP_PROXY`; it dials the in-network relay
(`cmd/proxyrelay`, compose service `proxyrelay`, port 8888, no auth, not
published). The relay applies the same policy per navigation and refuses private
targets, so a page cannot use it to reach the metadata service.

Metrics: `tavilyd_proxy_pool_size{state="total|healthy"}` and the per-request route reason
are exposed on the internal listener; `/health` lists `proxy` under optional
dependencies with the pool snapshot.

**Caveat**: a residential pool is a sub-processor. Say so in your privacy policy
before enabling one, and keep host rules for the sites that asked you not to
proxy.

## `/research`

```bash
curl -sS -X POST http://localhost:8080/research \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -d '{"query":"state of open-source LLM inference","model":"mini"}' | python3 -m json.tool
```

Create returns `202` (job id) when queued; poll `GET /research/{id}` until 200.
Progress is available as SSE with `text/event-stream`. Requires `LLM_BASE_URL`
and `RESEARCH_ENABLED`; results are stored in Redis for 24 h.

### Browsing

`{"input":"…","browse":true}` also lets the agent drive a real browser: it opens
up to three of its sources, follows at most two same-host links per page (it
prefers links that read like `next`, `page` or `docs`), and folds the text it
read into the evidence the report is written from. Sources reached that way carry
`"via": "browse"`, and a page that `security.ScanInjection` flagged carries an
`"injection"` report naming the patterns. The job reports `browse_steps`, and
`browse_fallback` (`browser not configured`, `host_blocked`, `budget`, …) when
browsing produced nothing; it never fails a job. SSE clients see a `browsing`
stage with `opened <host>` or `skipped: <reason>`.

Everything is capped at the runtime, not here: `BROWSE_MAX_STEPS` (12) actions
per session, `BROWSE_BUDGET` (45 s) of wall clock, `BROWSE_MAX_BYTES` (2M) of
text per page, `BROWSE_ALLOWED_HOSTS` (empty means the seed page's host) and
`BROWSE_MAX_SESSIONS` (2) tabs per process. Browsing exists only when
`BROWSE_ENABLED` is on and `BROWSER_URL` names a DevTools endpoint; otherwise
`/research` runs the search/extract loop unchanged. The runtime, including what
it refuses and why, is in [docs/browse.md](docs/browse.md).

A create may carry `session_id` (body field or `X-Session-Id` header). Unlike the
search family it is not only echoed: it is stored on the job, so
`GET /research/{id}` returns it minutes later and a poll can be joined to the run
that started it. See [Session correlation](#session-correlation-session_id).

Both calls need a key, and a job is readable only by the key that created it —
any other key gets `404` so an id cannot be probed. Streams clear the server's
absolute write deadline for their own connection and heartbeat every 15 s, which
is what lets a 90–300 s research run finish over a 30 s `HTTP_WRITE_TIMEOUT`;
if the heartbeat write fails the job is cancelled. Behind nginx, set
`proxy_buffering off` and `proxy_read_timeout 600s` for `/research` or the proxy
will buffer or cut the stream.

### When a create is refused

`POST /research` answers `429` for two different reasons, and they need different
behaviour from the client, so the response says which one:

| `X-Research-Reason` | Body | `Retry-After` | What to do |
|---|---|---|---|
| `key_limit` | `this key already has 2 research job(s) running (limit 2): wait for one to finish, or raise RESEARCH_MAX_JOBS_PER_KEY` | `10` | serialise: one research job at a time per key, or raise `RESEARCH_MAX_JOBS_PER_KEY` |
| `queue_full` | `research backlog is full (16 waiting, limit 16): retry shortly` | `2` | the replica is behind: retry, or raise `RESEARCH_QUEUE` / `RESEARCH_WORKERS` |

Both are counted in `tavilyd_research_rejected_total{reason="key_limit|queue_full"}`.
A storage outage is not a rate limit: it stays `503`, carries no `Retry-After` and does
not increment that counter.

### Queue durability

The research backlog lives in Redis, not in the process
(`research:q:v1:<replica>`, with in-flight ids in `research:proc:v1:<replica>`):

- **A restart does not lose queued work.** The ids are still in this replica's list,
  and the worker drains them as soon as it starts.
- **A dead replica's work is adopted.** Every replica refreshes
  `research:alive:v1:<replica>` (TTL 15s, every 5s). A supervisor looks every 10s for
  lists whose owner key expired and moves both the queued *and* the in-flight ids into
  its own list, so a job that was running when its replica died is finished by a
  sibling - usually within half a minute. `LMOVE` is atomic per id, so two supervisors
  split the backlog instead of running the same job twice.
- **Execution stays on the replica that accepted the request** while that replica is
  alive, because the SSE subscriber lives there. After a failover the stream is gone
  with its replica; `GET /research/{id}` keeps working (the job is in the store) and
  reports the final result.
- `REPLICA_ID` names the replica and must stay stable across restarts. `RESEARCH_QUEUE`
  caps the backlog **per replica**. Cancelling a job that is still queued only works
  on the replica that owns it.

### Job retention

`RESEARCH_RESULT_TTL` expires the Redis copy of a job, not the Go heap:

- `RESEARCH_JOB_TTL` (default `30m`) drops a finished job older than that; `0`
  disables it, and a non-zero value below `1m` is rejected at startup.
- `RESEARCH_MAX_JOBS` (default `500`) caps the map, oldest finished jobs first;
  `0` disables it.
- A queued or running job is never evicted, whatever its age.

Eviction frees heap, not history: `GET /research/{id}` still answers from Redis
until `RESEARCH_RESULT_TTL` (24 h) removes the stored copy.

## Idempotent retries

Any `POST` accepts an `Idempotency-Key` header. The first call executes and its
response is stored for `IDEMPOTENCY_TTL` (default `24h`); every later call with
the same key and the same API key is answered from that record, marked with
`X-Idempotent-Replay: true`.

```bash
curl -sS -X POST http://localhost:8080/research \
  -H 'Content-Type: application/json' -H "Authorization: Bearer $KEY" \
  -H 'Idempotency-Key: 6f1e0f2c-annual-report' \
  -d '{"input":"What changed in AI infra in 2026?","model":"pro"}'
```

What is guaranteed:

| Case | Behaviour |
|---|---|
| retry with the same key | stored response replayed; handler never runs again |
| two concurrent retries | serialised in-process, executed once |
| first attempt returned 5xx | **not** stored, so the retry can succeed |
| event stream (`stream: true`) | not replayed; the retry executes normally |
| response body above 4 MiB | not stored; the retry executes normally |
| same key from a different API key | independent record (keys are per caller) |
| key shorter than 8 or outside `A-Za-z0-9._:-` | ignored, flagged with `X-Idempotent-Replay: ignored-invalid-key` |
| `IDEMPOTENCY_TTL=0` | feature disabled |

Keys are hashed before they reach Redis, so the store never contains the client's
string in clear text.

## Usage and credits

`GET /usage` returns per-key counters/credits. Counters increment for every
authenticated API request (including `/usage` itself); credits are charged
regardless of `include_usage`:

| operation | credits |
|---|---|
| search basic/fast/ultra-fast | 1 |
| search advanced | 2 |
| extract | ceil(successful URLs / 5), ×2 advanced |
| map/crawl | ceil(pages / 10) |
| research mini | 4 |
| research pro | 15 |

`tokens_in`/`tokens_out` are a 4-characters-per-token **estimate** for
accounting, not tokenizer-exact. `rate_limit` reports the per-key token bucket
(`rps`, `burst`, `rpm`). `include_usage: true` still adds the Tavily-style
`usage` object to the response; accounting happens either way.

### Invoice export (`format=csv`)

`GET /usage?format=csv` returns the same counters as a CSV file instead of JSON,
with `Content-Disposition: attachment` so a browser downloads it. Selectors:

| Query | Rows |
|---|---|
| `?format=csv` or `?period=all&format=csv` | one `all-time` row |
| `?period=2026-11&format=csv` | that month |
| `?format=csv&from=2026-01&to=2026-06` | one row per month, oldest first, plus a `total` row |

The columns are fixed: `period, period_start, period_end, key_id, requests,
searches, extracts, maps, crawls, research, credits, tokens_in, tokens_out,
last_used, quota_period, credit_limit, credits_remaining`. They are append-only.

Rules that matter when you bill from this file:

- `key_id` is the key **fingerprint** (16 hex characters, the same id `GET /keys`
  lists). The token itself never appears in an export.
- `period_start`/`period_end` are empty on the lifetime row and on `total`:
  neither is a calendar window.
- `credits_remaining` is filled only when the row's window is the enforced quota
  window (`quota_period` says which). A count for any other window would be
  meaningless, and an empty cell is better than a wrong number.
- `credit_limit` is `0` when no quota is configured and empty on the `total` row.
- A range is limited to 24 months (`400` beyond it), `from` and `to` must both be
  `YYYY-MM`, `to` may not be in the future, and using `period` together with
  `from`/`to` is a `400`.
- The JSON shape is unchanged, so existing clients keep working; `format=json` is
  accepted explicitly for symmetry.

`CREDIT_LIMIT` (default 0 = unlimited) is an all-time per-key cap. A request
that would cross it is rejected **before** search/extract work with `402 Payment
Required` and `X-Credits-Limit`, `X-Credits-Used`, `X-Credits-Remaining`
headers. `429` remains the per-second rate limit. The check fails open if Redis
is unavailable so a cache outage cannot take the API down.

## Debugging a request

Every response carries `X-Request-ID`; error bodies repeat it next to
`detail.error`. That one value is the join key for everything the server wrote
about the request:

```bash
grep '"request_id":"7d1f0c4e-9c1a-4f2b-8c33-2b0f5d9d1f7a"' /var/log/tavilyd.log
```

You will see the access line and, for a failure, one detail line:

```json
{"level":"ERROR","msg":"request failed","request_id":"7d1f…","route":"POST /search",
 "path":"/search","method":"POST","status":502,"outcome":"server_error",
 "message":"Upstream search service unavailable","error":"502: …","cause":"…"}
```

Useful greps:

| Goal | Filter |
|---|---|
| incidents only | `"outcome":"server_error"` |
| reranker degradation | `"reranker unavailable, falling back to BM25"` |
| caller mistakes | `"outcome":"client_error"` |
| crashed handlers | `"msg":"panic recovered"` (carries a `stack`) |
| dependency retries | `"msg":"searxng transient failure, retrying"` |

A client-side run is joined with `X-Session-Id` instead: the value the caller sent
as `session_id` (or in that header) comes back on every response of that request,
including the error paths that run after validation, so one run can be collected
without the caller having stored every `request_id`. The server does not log it by
default — it is the caller's identifier, not ours.

Levels are deliberate: 5xx logs at `ERROR`, other 4xx at `INFO`, and 401/404/429
at `DEBUG` so scanners do not drown the log. `LOG_LEVEL=debug` also adds the
file:line source of every line.

Ranking questions do not need the log. "Did the GPU rank this request?" is
answered by `X-Rerank-Engine`, `X-Rerank-Degraded` and `X-Rerank-Reason` (see
[Ranking provenance](#ranking-provenance-x-rerank-)). "Is the GPU ordering
actually better?" is answered by `debug_ranking`, which returns both top-3 lists
for the same candidates (see [Ranking comparison](#ranking-comparison-debug_ranking)).

## Health model

```bash
curl -sS http://localhost:8080/health | python3 -m json.tool
```

- **core**: `redis`, `searxng`, `reranker`, `browser` — decide `ok` / `degraded`
  / `down`. A slow core probe (redis >250 ms, network deps >2 s) is degraded.
- **optional**: `llm`, `proxy`, individual `engine:<name>` — listed under
  `optional` and `optional_degraded`; they do not flip overall status when the
  core is healthy.
- The LLM probe runs in the background (30 s interval, 5 s timeout, retry once);
  three consecutive failures mark the optional LLM degraded. `/health` never
  probes the LLM inline.

## SDKs and framework clients

Any Tavily-compatible client works by changing its base URL.

**Python (`tavily-python`)**

```python
from tavily import TavilyClient

client = TavilyClient(api_key="<API_KEY>", base_url="http://localhost:8080")
res = client.search("kubernetes readiness probe", max_results=5)
```

**LangChain / LlamaIndex** — point the Tavily integration at the same base URL
(or the equivalent environment variable your integration exposes) and keep the
rest of the configuration unchanged. The API accepts Tavily's documented fields
and returns Tavily's response envelope.

**h2c** — the server supports HTTP/2 cleartext (prior knowledge). Plain HTTP/1.1
works for all clients.

## Chat proxy (`cmd/chatproxy`)

`cmd/chatproxy` is a separate binary that turns the search API into an
OpenAI-compatible chat endpoint. Any OpenAI client can point at it; the model it
reaches gets three tools - `search`, `news` and `crawl` - answered by the local
tavilyd, and the proxy runs the tool loop until the model answers.

```bash
make chatproxy
UPSTREAM_BASE_URL=http://model:8000/v1 UPSTREAM_MODEL=Qwen4 \
TAVILYD_URL=http://localhost:8080 TAVILYD_API_KEY=$API_KEY \
  ./bin/chatproxy

curl -s localhost:8091/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"messages":[{"role":"user","content":"What changed in Go 1.27? Cite the source."}]}'
```

| Route | Purpose |
|---|---|
| `POST /v1/chat/completions`, `/chat/completions` | The tool loop, streaming or not |
| `GET /v1/models`, `/models` | The configured model |
| `GET /healthz` | Probe: status, model, tools, limits; no credential |

| Variable | Default | Meaning |
|---|---|---|
| `UPSTREAM_BASE_URL` | - (required) | OpenAI-compatible base ending in `/v1` |
| `UPSTREAM_MODEL` | - (required) | Model name sent upstream |
| `UPSTREAM_API_KEY` | empty | Server-side upstream credential; never logged or returned |
| `TAVILYD_URL` / `TAVILYD_API_KEY` | `http://127.0.0.1:8000` / empty | Local API and its bearer token |
| `CHATPROXY_ADDR` | `:8091` | Listen address |
| `CHATPROXY_AUTH_KEYS` | empty | Comma-separated gateway keys (empty = open) |
| `CHATPROXY_MAX_ROUNDS` | `4` | Tool rounds before a forced final answer |
| `CHATPROXY_TIMEOUT` / `CHATPROXY_TOOL_TIMEOUT` | `120s` / `60s` | Whole request / one tool call |
| `CHATPROXY_MAX_BODY_BYTES` / `CHATPROXY_MAX_UPSTREAM_BYTES` | 8 MiB / 32 MiB | Size caps |
| `CHATPROXY_MAX_TOOL_RESULT_BYTES` | 24576 | How much JSON one tool result may hand the model |

Notable behaviour: the final answer is passed through byte for byte (unknown
upstream fields survive), streaming forwards text deltas the moment they arrive
and never leaks an intercepted tool call to the client, `session_id` (body or
`X-Session-Id`) is echoed and sent with every tool call, and gateway auth is
separate from the upstream and tavilyd credentials. `/news` falls back to
`/search` with `topic=news` while a deployment has no `/news` route.

Full reference - loop semantics, mixed client tools, error codes, the compose
profile and the limits: [docs/chat-proxy.md](docs/chat-proxy.md).

## Deployment

```bash
cp .env.example .env
# set SEARXNG_SECRET and API_KEY
docker compose up -d --build
docker compose ps
```

GPU reranking needs the NVIDIA Container Toolkit and the CDI device request used
by the `reranker` service. For a CPU-only host, use
`docker-compose.cpu-reranker.yml` (slower, but keeps the API contract). Details
and troubleshooting are in the README.

## Compatibility notes

Tavily parity is documented in the README under **Compatibility notes**. In
short: all documented request fields are accepted, unknown fields are ignored,
`include_images` is best-effort (per-result `<img>` URLs plus top-level image
results); approximated features degrade rather than erroring. The Exa facade
returns `costDollars.total=0` and caps `numResults` at 20. Contract tests validate responses against Tavily's OpenAPI schema in
`internal/api/contract_test.go`.

The vendored spec at `internal/api/testdata/tavily-openapi.json` carries three
tavilyd extensions on top of Tavily's published document: an additive `/news` path
whose request body and 200 response are `$ref`s to the `/search` schemas (so the
endpoint cannot drift into a second contract), an additive `/images` path with
schemas of its own (per-query statuses and image rows are not a shape Tavily
documents), and the optional `session_id` property on the `/search` request and
response. All three are marked in their descriptions,
`TestContractNewsReusesSearchSchemas` fails if `/news` is forked, and
`TestContractImages` validates a real `/images` response against the spec.

## Contributing and license

See [CONTRIBUTING.md](CONTRIBUTING.md). MIT — see [LICENSE](LICENSE).
