# Benchmarks

All numbers below are measured on the deployment host, not estimates. The host
has 20 cores, 61 GB RAM, a Quadro P4000 8 GB (cc 6.1) and an SSD; the API runs
as a distroless container with Redis 7 and SearXNG on the same bridge network.
Latency is wall-clock from the client, cold (`?nocache=1`) unless stated.

## How to reproduce

```bash
# 20-query cold/warm latency and result counts
python3 scripts/funnel_bench.py

# 60/100-query judged quality eval (needs LLM_BASE_URL)
KEY=$(grep '^API_KEY=*** .env | cut -d= -f2)
python3 scripts/quality_eval_queries.py "$KEY" new
python3 scripts/quality_eval_extended.py "$KEY" new

# staged benchmark harness
make bench
```

## Discovery backend — SearXNG vs a Go metasearch engine

Both backends were run at the same time, in containers on the same host, so they share
one egress IP, one DNS path and one machine. Two experiments, because "default config"
and "same engines" answer different questions.

### 1. Default configuration (what a fresh install does)

SearXNG `searxng/searxng:latest` with JSON enabled; the Go engine with its 70 enabled
engines. 12 fixed queries, two rounds, sequential:

| backend | ok | p50 | p95 | results/query | notes |
|---|---|---|---|---|---|
| Go metasearch | 20/20 | 1164 ms | 1760 ms | **114.4** | 8-9 engines answering per query, stable across rounds |
| SearXNG | 20/20 | 383 ms | 865 ms | 12.0 | only `google cse` answered; round 2 returned **0 results** for every query once Google throttled it |

The SearXNG run is fast because it is nearly empty: 20 results in round one, then HTTP
200 with `results: []` in round two. That is the dangerous shape for a search product —
a 200 with nothing in it, with no error for the caller to notice.

### 2. Matched engine set (`engines=bing,brave,wikipedia` on both)

8 queries, container against container:

| backend | p50 | mean | results/query | empty responses |
|---|---|---|---|---|
| Go metasearch | **554 ms** | 542 ms | 13.2 | 0/8 |
| SearXNG | 975 ms | 1030 ms | **33.0** | 0/8 |

SearXNG returns ~2.5× more results per engine set and takes ~1.8× longer; the top-10 URL
overlap between them is **0.52** (mean Jaccard over 5 queries, 0.33-0.82 per query), so
they are not returning the same list twice — SearXNG surfaces more, the Go engine
surfaces less and faster.

### What this means for tavilyd

- tavilyd needed **no code change** for the Go engine: `SEARXNG_URL` pointing at it was
  enough. The JSON carries `query`, `results[].url/title/content/engine/score/category`,
  `number_of_results`, `unresponsive_engines` and `publishedDate`, which is what the
  client parses; only `thumbnail` is absent (the Go engine emits `thumbnail_src`, which
  matters only for image results).
- On a datacenter IP, engine **breadth** decides whether a backend works at all. SearXNG's
  curated set was blocked; the Go engine's wider set still produced 114 results/query.
- Per-query latency is not where either wins: discovery is 1.3 s of a 3.5 s `POST /search`
  (`cache=0;search=1307;tier1=7812;tier2=0;total=3510`), and extraction is the rest.

### Reproducing

```bash
docker run -d --name searxng-bench -p 8887:8080 -v ./searxng-settings:/etc/searxng searxng/searxng:latest
docker build -t metasearch:bench .            # in the metasearch repository
docker run -d --name ms-bench -p 8898:8888 -e METASUCHERENGINE_BIND_ADDRESS=0.0.0.0 metasearch:bench

BASE_A=http://127.0.0.1:8898/search NAME_A=meta BASE_B=http://127.0.0.1:8887/search NAME_B=searxng python3 bench/ab_discovery.py
```

SearXNG needs `search.formats: [html, json]`, `general.contact_url` (the wikipedia
engine refuses to load without it) and `server.limiter: false` for a benchmark.

## Search latency — current deployment

10 queries, `max_results=10` for basic and `5` for fast/ultra-fast:

| depth | p50 | p95 | avg results |
|---|---|---|---|
| `basic` | **2837 ms** | 4529 ms | 7.6 |
| `fast` | **2062 ms** | 3522 ms | 4.4 |
| `ultra-fast` | **1238 ms** | 1332 ms | 5.0 |
| warm cache | **0.8 ms** | — | — |

Targets were `basic ≤ 1.8 s`, `fast ≤ 1.2 s`, `ultra-fast ≤ 0.5 s`. They are
**missed** on the current deployment; discovery (1–2 s through the proxy
instance) is the floor. Earlier, direct-only discovery reached `basic` p50
1642 ms but with fewer engines and more suspensions.

### Stage breakdown (representative requests)

| query | depth | cache | search | tier 1 | tier 2 | rerank | total |
|---|---|---|---|---|---|---|---|
| kubernetes readiness probe | basic | 0 | 2005 | 3013 | 0 | 440 | 3282 |
| kubernetes readiness probe | fast | 0 | 1054 | 1674 | 0 | 0 | 1514 |

`X-Timing` reports these stages on every response. Tier-1 and search overlap
partially; totals are wall-clock, not a sum of stages.

## Feature verification and latency — 2026-12-31

These numbers are from a second, deliberately smaller host than the deployment
host above: Windows 11, Intel i5-11400H (6C/12T), 16 GB RAM, Docker Desktop.
The API is one process, Redis and SearXNG run locally, and `RERANK_PROVIDER=none`
(BM25 ranking, no GPU cross-encoder). Browser features use headless Chrome 159;
research uses Qwen4 over HTTP; embeddings use bge-m3 over HTTP. Absolute latency
is therefore **not** comparable to the GPU sections above; the status column and
the warm/cold ratio are the useful parts.

### Search

| case | ok | p50 | p95 | notes |
|---|---:|---:|---:|---|
| cold, 10 unique queries, sequential | 10/10 | **2811 ms** | 3336 ms | min 1897 ms, max 4200 ms |
| cold, 6 unique queries, concurrency 3 | 6/6 | **4501 ms** | 4777 ms | wall 10.0 s, 0.60 queries/s |
| warm, same query, 10 requests, concurrency 5 | 10/10 | **3.2 ms** | 8.7 ms | 281 req/s, in-process cache |
| `include_answer` | 200 | **3900 ms** | — | answer 403 chars after `LLM_ANSWER_TIMEOUT=10s` |

The default `LLM_ANSWER_TIMEOUT` is 1.5 s; with a remote LLM that is too short and
the response carries `X-Answer-Status: unavailable`. Raising it to 10 s produced
the answer above at no extra search latency.

SSE, same query:

| event | time |
|---|---:|
| `meta` | 4 ms |
| `discovery` stage | 927 ms |
| `results` stage | 2922 ms |
| `done` | 2923 ms |

### Feature matrix

| feature | HTTP | time | actual output |
|---|---:|---:|---|
| snapshot capture | 200 | 1970 ms | 3 results, `snapshot_uid` returned |
| snapshot replay | 200 | **2 ms** | same UID, 3 results, `X-Snapshot: 20261231` |
| `GET /snapshots/{uid}` | 200 | <5 ms | query, `captured_at`, `expires_at`, cache key, params hash |
| screenshot (example.com, 640 px) | 200 | 1320 ms | 61,955-byte PNG |
| PDF extract (2-page fixture) | 200 | 1320 ms | 142 chars, `## Page 2` present |
| structured extract (`format=json`) | 200 | 710 ms | `deterministic`, title/description/word_count |
| index seed (2 local pages) | 201 | 30 ms | 2 indexed, 0 failed |
| `index_only` search | 200 | **3 ms** | `X-Search-Source: index`, 1 result |
| `/exa/contents` (2 local pages) | 200 | 940 ms | 2 results, 0 failed statuses |
| `/exa/search` neural | 200 | 5270 ms | 3 results, semantic scores 0.560/0.587/0.364 |
| `/exa/findSimilar` | 200 | **20 ms** | 3 neighbours |
| `/map` (example.com) | 200 | 560 ms | 0 URLs — the page has no links, correct |
| `/crawl` (example.com, limit 2) | 200 | 1740 ms | 1 page extracted |
| research, `browse:true` | 200 | **30.1 s** | 4 browser steps, 5 sources, 3905-char report |
| MCP large-crawl approval | — | **1 ms** | `approval_required`, 26 pages, signed token |
| MCP confirm + real crawl | 200 | **412 ms** | `isError:false`, crawl result returned |
| MCP token replay | — | <1 ms | `token_already_used` rejected |
| minimal 2-container stack | 200 | **3410 ms** | 5/5 unique queries, p95 3420 ms, BM25 only |

All feature calls returned the expected status: 14/14 error cases matched their
documented codes (401 missing/bad key, 400 missing query / `max_results=21` /
PII email / bad URL / bad depth / `index_only+stream` / private screenshot /
width 9999, 403 customer `debug_ranking`, 404 unknown route, 200 admin
`debug_ranking`).

### What these numbers say

- **Warm-cache search is ~870× faster than cold** on this host (3.2 ms vs 2811 ms).
  That is the local index/cache argument in one line.
- **Cold concurrency does not scale linearly** with a single SearXNG: 3 concurrent
  queries moved p50 from 2.8 s to 4.5 s and throughput to 0.6 q/s. SearXNG is the
  bottleneck, not the Go API.
- **BM25-only is fast enough for the feature set** (snapshot replay 2 ms, index
  3 ms), but ranking quality is lower than the GPU path; the `X-Rerank-Engine`
  header makes that visible.
- **Research is LLM-bound**: 30 s for a 5-source mini report with Qwen4, including
  4 browser steps. The search API is not the long pole.
- **MCP approval is free** (1 ms) and the crawl itself dominates (412 ms for
  example.com).

### Caveats for this run

- No GPU reranker was running; every search reported `X-Rerank-Engine: bm25` and
  `X-Rerank-Reason: tei_disabled`. The GPU-vs-BM25 comparison path was exercised
  with `debug_ranking` (admin), which returned an empty `gpu_top3` and a BM25
  top-3 with `reason: tei_disabled`.
- SearXNG upstream engines vary by minute; cold numbers are a snapshot, not a
  service-level guarantee.
- The host is a laptop-class Windows machine with Docker Desktop, not the 20-core
  deployment host used elsewhere in this file.
- Qwen4 and bge-m3 are remote HTTP services; their network time is included in
  research/answer/semantic numbers.

## Quality — BM25 vs Jina reranker-v2 — 2026-12-31

Same candidates, two scorers. The endpoint is
`http://47.121.133.38:8080` with `jina-reranker-v2`; it exposes both the TEI
shape (`POST /rerank`, raw logits) and the Jina shape (`POST /v1/rerank`,
`relevance_score`). `RERANK_PROVIDER=tei` points at the TEI shape and works
without a proxy.

### Method

1. Run 10 fixed queries with BM25 (`RERANK_PROVIDER=none`), `max_results=10`,
   `?nocache=1`. Store the 91 returned titles, snippets and BM25 scores.
2. Send the same query + title/content passages to Jina `/rerank` in one
   request per query (10 requests, 91 passages total). Jina latency is measured
   separately.
3. Compare ranks and scores. Raw scores are not comparable (BM25 is 0-1
   after the floor squash; Jina returns logits), so the tables use rank
   statistics and min-max-normalised Pearson.
4. Then run the same 10 queries through tavilyd with `RERANK_PROVIDER=tei` and
   admin `debug_ranking=true`. That path re-scores the **same captured
   passages** with Jina and BM25 and returns each top-3, so it measures the
   actual pipeline rather than a replay of snippets.

### Direct comparison (BM25 top-10 snippets vs Jina)

| metric | value |
|---|---:|
| queries / passages | 10 / **91** |
| top-1 agreement | **1/10** (10%) |
| top-3 overlap | **1.3 / 3** (43%) |
| top-5 overlap | **3.2 / 5** (64%) |
| mean rank displacement, all docs | **2.455 positions** |
| Spearman rank correlation | **0.232** |
| Pearson, min-max normalised | **0.321** |
| nDCG@5 of BM25 order vs Jina ideal | **0.755** |
| Jina `/rerank` p50 | **1198 ms** |
| Jina `/rerank` p95 | **4257 ms** |

Per-query top-3 overlap ranges from 0 to 3; the two worst cases were
`docker compose healthcheck` (0) and `kubernetes readiness probe` (0). The
best cases were `python asyncio event loop` and `sqlite wal mode` (3 each).
`nDCG@5=0.755` means BM25 keeps about 75% of the ideal DCG that the Jina
ordering would produce, with the remaining 25% lost mostly in positions 1-3.

### Composite quality score (0-10)

A single closeness number, with the weights written down so it can be argued
with. Jina is the 10/10 reference; BM25 is scored on the same candidates.

| signal | weight | BM25 | weighted |
|---|---:|---:|---:|
| top-1 agreement | 10% | 1.0/10 | 0.10 |
| top-3 overlap | 20% | 4.3/10 | 0.87 |
| top-5 overlap | 30% | 6.4/10 | 1.92 |
| nDCG@5 | 40% | 7.6/10 | 3.02 |
| **composite** | **100%** |  | **5.9/10 ≈ 6/10** |

So the short answer to "BM25 kitna close hai?" is **6/10**: the top-5 tail is
reasonably close, the top-1 is not. The weights emphasise nDCG and top-5
stability because that is what most callers see; weighting top-1 higher would
push the score toward 2/10. This is **relative closeness to Jina**, not an
absolute relevance grade, and a different reranker would move it.

### End-to-end `debug_ranking` (same captured passages)

| metric | value |
|---|---:|
| HTTP / engine | **10/10 200**, `X-Rerank-Engine: tei`, `X-Rerank-Degraded: false` |
| top-1 agreement | **2/10** |
| top-3 overlap | **1.7 / 3** (57%) |
| mean rank displacement, common top-3 docs | **1.09 positions** |
| search p50 with debug pass | **6520 ms** |
| search p95 with debug pass | **10700 ms** |
| normal TEI search, representative | **5374 ms** total, `rerank=1797 ms` |
| BM25-only search, same host | **2811 ms** p50 |

The debug pass adds an extra Jina call; the normal TEI search is lower. The
reranker stage itself is roughly **1.8 s** per search on this remote endpoint.

### What it means

- The two rankings are **not close**: top-1 agrees only 1-2 times out of 10,
  and top-3 overlap is about half. A BM25-only deployment is a different
  product from a cross-encoder deployment, not a slightly cheaper one.
- Top-5 overlap is 64%, so most of the tail is stable; the disagreement is
  concentrated at the top, which is exactly where quality matters.
- The reranker is a **reorderer, not a filter**: it never adds candidates, so
  recall is decided by discovery and extraction before this stage.
- The page score is the **best chunk**, not an average; chunking and
  `basic`/`advanced` preselection can change the top list even with the same
  reranker.
- Spearman 0.23 does **not** mean Jina is better. It means the orderings are
  different; judging which is better needs relevance labels or an LLM judge.
  The nDCG number only measures how much of Jina's ordering BM25 preserves.
- Raw score deltas are not a quality metric: Jina's logits can be negative and
  BM25 is floored/squashed. Use rank correlation, overlap and judged nDCG.

### Integration caveats

- Jina's endpoint has no `/health` (it answers `405`), which is why tavilyd
  reports `reranker: degraded` in `/health` even though `/rerank` works and the
  response says `X-Rerank-Engine: tei`. A health path for this provider is a
  follow-up; the scoring path itself is unaffected.
- Snippets were used for the direct pass, not full page bodies; the end-to-end
  `debug_ranking` uses the extracted passages tavilyd actually scores, which is
  the more faithful number.
- This host is the same laptop-class machine as the section above; absolute
  latency is not comparable to the 20-core deployment host.

## Exa facade latency

Three distinct cold queries, `type=auto`, `numResults=3`, `contents.highlights`:

| query | HTTP | time | results |
|---|---|---|---|
| cold … kubernetes | 200 | 4914 ms | 1 |
| cold … golang | 200 | 3433 ms | 1 |
| cold … paneer recipe | 200 | 4831 ms | 3 |

No 504/TIMEOUT. Stage sample: `search=2006ms tier1=1022ms rerank=294ms
total=4725ms`. The facade has an 8 s budget because per-result image extraction
is enabled; Tavily's `/search` keeps the 6 s budget. A warm/cached Exa response
was observed at ~0.2 s. `costDollars.total` is always 0.

## Quality — 60 queries, one run per config

Qwen judge, rubric 0/1/2, top-5 results, prompt in
`scripts/judge_relevance.tmpl`.

| config | P@3 | P@5 | junk top-1 | avg results | p50 |
|---|---|---|---|---|---|
| old (no snippet fallback, floors) | 0.82 | 0.74 | 13% | 4.9 | 2927 |
| floor=0 (old code) | 0.82 | 0.70 | 12% | 8.3 | 2383 |
| new (snippet TEI + fallback + floors) | **0.92** | **0.89** | **7%** | 7.1 | 2540 |

The first "new" run was invalid: `SNIPPET_FALLBACK` was a dead config field, so
the run silently used fallback-off. After wiring it the same queries scored
P@5 0.89. This is why new env vars require loader tests.

## Quality — 100 queries × 3 cold runs (extended)

60 original + 40 new queries across tech, news, finance, how-to, people/company,
India local and Hindi. Mean and spread across three runs:

| config | P@3 mean (spread) | P@5 mean (spread) | junk top-5 | avg results | p50 |
|---|---|---|---|---|---|
| old | 0.884 (0.041) | 0.758 (0.115) | 24.2% | 5.0 | 3170 |
| **floor=0** | **0.988 (0.004)** | **0.969 (0.007)** | **3.1%** | 8.5 | **2019** |
| new (floors 0.10/0.05) | 0.943 (0.041) | 0.902 (0.072) | 9.8% | 6.9 | 2692 |

Finding: once snippets are cross-encoded and the fallback is wired, the floor is
the weaker option — it removes relevant low-score pages and forces snippet
backfill. Floor=0 wins P@5, junk and latency. Production currently runs the
requested floors (0.10/0.05/0.02); switching to floor=0 is an env-only change.

Raw, sanitized per-query data (URLs and scores, no page bodies) is in
`bench/quality/`:

```
old.json, floor0.json, new.json                      # 60 queries
extended-old.json, extended-floor0.json, extended-new.json   # 100 x 3
```

## Reranker (GPU)

48 chunks × ~350 tokens, batch 16, `bge-reranker-v2-m3`:

| dtype | median | best | chunks/s |
|---|---|---|---|
| fp32 | 1391 ms | 1384 ms | 34.5 |
| fp16 | 1319 ms | 1312 ms | 36.4 |

FP16 is only ~5% faster on Pascal (no fast FP16 path). VRAM peak for the service
was **3830 MiB**; steady state ~2.8 GB. A previous direct-discovery run measured
`basic` 1132 ms / `advanced` 2050 ms / cache 1 ms with rerank 338/930 ms — useful
as a reranker cost reference, not as current end-to-end latency.

## Engines

300 diverse queries, direct instances, before the current exclusions:

| engine | results/query | p50 | empty rate |
|---|---|---|---|
| bing | 19.4 | 628 ms | 0% |
| duckduckgo | 19.1 | 620 ms | 0% |
| brave | 19.2 | 623 ms | 0% |

Full per-engine tables: `bench/engines.md`. In the current deployment brave is
IP-blocked (`too many requests` direct, `timeout` via proxy) and is excluded;
rotation uses bing, duckduckgo and yahoo, with google-cse occasionally
contributing. Suspensions are burst-driven; `search.suspended_times` is set to
120 s (access denied / too many requests) and 600 s (CAPTCHA).

## Proxy

Measured with the rotating gateway:

| metric | value |
|---|---|
| DNS | ~2 ms |
| TCP connect | ~10 ms |
| TLS to proxy | 1.0–5.9 s (median ~1.5 s) |
| TTFB | ~2.1 s |
| reused connection | ~0.6 s |
| egress | 200 via `--proxy-insecure` |

The handshake, not the endpoint, is the proxied-discovery floor. Use
`--proxy-insecure` when testing a self-signed proxy; `curl -k` does not apply to
the proxy certificate.

## Cache and storage

| path | measured |
|---|---|
| warm search (LRU) | 0.8–1 ms |
| Redis cache hit | ~1–3 ms |
| extract cache hit | 1.8 ms for 22,620 chars |
| clean stage | p50 < 10 ms, mean ~12.7 ms |

## Resource footprint

| resource | usage |
|---|---|
| API RSS | ~150–250 MB under normal load |
| reranker VRAM | 2.8–3.8 GB |
| Redis | capped at 4 GB (`allkeys-lru`) |
| browser | 4 GB shm, memory-limited |
| disk | model cache + Redis AOF; keep ≥8 GB free for builds |

## Caveats

- The LLM judge is approximate; the prompt is committed so runs are comparable.
- Junk rate is reported for top-5; tail junk beyond position 5 is not scored.
- Proxy and engine availability vary by minute; re-run before quoting numbers.
- Latency numbers are from a single host; they include client and network time.
