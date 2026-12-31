# Search architecture

The `/search` pipeline turns a query into ranked, extracted passages with a
single request-scoped deadline. This document focuses on discovery, extraction,
ranking and the failure paths that keep results flowing.

## Pipeline

```mermaid
flowchart TB
    q["POST /search"] --> auth["auth + rate limit + quota"]
    auth --> cache{"LRU<br/>Redis L2"}
    cache -->|hit| resp["200 + X-Timing<br/>+ X-Rerank-*"]
    cache -->|miss| sf["single-flight"]
    sf --> disc["discovery"]
    subgraph disc["discovery"]
        direct["SearXNG direct"]
        proxy["SearXNG proxy"]
        merge["URL dedupe + merge\nengine used/suspended"]
    end
    disc --> extract["hedged extraction"]
    subgraph extract["extraction"]
        t1["tier 1: uTLS HTTP"]
        t2["tier 2: Chromium"]
        snip["snippet fallback"]
    end
    extract --> rerank["chunk + rerank"]
    rerank --> floor["score floor + lazy backfill"]
    floor --> resp
```

## Discovery

- Two engines per query are selected round-robin from `SEARCH_ENGINES`.
- A blocked engine gets a client-side cooldown (`SEARCH_ENGINE_COOLDOWN`).
- For `basic`/`advanced`, the **direct and proxied SearXNG instances are queried
  in parallel** and results are unioned by canonical URL. One blocked instance
  therefore cannot reduce a query to a single engine.
- `fast`/`ultra-fast` use one instance to protect latency, falling back only
  when it returns nothing.
- Suspended engines are reported as `optional_degraded` but do not fail the
  request. `X-Timing` records the discovery stage.

## Extraction

| tier | mechanism | budget | when |
|---|---|---|---|
| 1 | uTLS HTTP, Chrome fingerprint, browser headers | `FETCH_BASIC_TIMEOUT` (2 s default) | every candidate |
| 2 | chromedp headless Chromium, images/fonts/media blocked | `FETCH_ADVANCED_TIMEOUT` (4 s) | `advanced` + short/challenge/non-HTML |

- Fetches are bounded by a weighted semaphore and an `errgroup`; the request
  context cancels stragglers.
- A failed or too-short page becomes its SearXNG snippet when
  `SNIPPET_FALLBACK=true`; it is never silently dropped.
- The initial fetch is `max_results + 2`; the extra pool is used lazily for
  backfill when the floor removes results.
- Every page is cached for 24 h (variant includes image mode), failures for
  5 min.

## Ranking

1. Markdown is split into ~350-token chunks with 50-token overlap, preferring
   heading/paragraph boundaries.
2. A lexical pre-filter keeps 1 chunk per page (`basic`) or 3 (`advanced`).
3. TEI-compatible `/rerank` scores the selected chunks; `fast` stays lexical.
4. Snippet-only documents are cross-encoded in one batch, overlapped with page
   fetching.
5. Per page, the best 1–3 chunks are assembled in document order; the page score
   is the best chunk score.
6. `MIN_RESULT_SCORE`, `MIN_RELATIVE_SCORE` and the snippet floor are applied.
   Fewer than `max_results` is valid; unused candidates are fetched for backfill
   only while the deadline allows.

### Provenance

The scoring call returns its own provenance (`internal/rerank.Meta`: engine,
degraded, reason) with the scores. The pipeline records it on the payload as
`rerank`, so a cache hit or a snapshot replay reports how the ranking it serves
was produced. `internal/api/ranking.go` turns it into `X-Rerank-Engine`,
`X-Rerank-Degraded` and `X-Rerank-Reason`; a stream reports the same object in its
`done` event because its status line is already written by then.

Nothing on the server remembers a "last call": two concurrent searches cannot
swap provenance, and the engine name always describes the pass that decided the
order — never the internal lexical pre-filter (`preselect`) or the discovery
snippet pre-score.

| engine | degraded | reason | when |
|---|---|---|---|
| `tei` | `false` | — | the GPU cross-encoder scored the selected chunks |
| `bm25` | `true` | `tei_unavailable` | TEI failed; BM25 answered, the search still succeeded |
| `bm25` | `true` | `tei_disabled` | no GPU reranker is configured |
| `bm25` | `true` | `fast_depth` | `search_depth: fast` is lexical by design |
| `bm25` | `true` | `deadline` | under 500 ms of budget left for a round trip |
| `none` | `false` | — | `ultra-fast` never reranks (requested, not degraded) |
| `none` | `true` | `no_extracted_pages` | every page failed; discovery snippets with a fixed score |

### Ranking comparison (`debug_ranking`)

An admin-only request flag (`ADMIN_KEY`, never a customer key) re-scores the
captured candidate passages with the GPU cross-encoder and with BM25 and returns
`ranking_compare` — `gpu_top3`, `bm25_top3`, the URL `overlap` and a `reason` when
the GPU leg is unavailable. The captured set is the exact list the main pass
scored, and the comparison never reorders `results`. It is the only extra GPU pass
in the codebase and only runs when asked; debug requests bypass the search cache
in both directions so a comparison can neither be served stale nor leak into a
normal response.

## Budgets and failure modes

| control | behavior |
|---|---|
| hard deadline | `REQUEST_DEADLINE` (6 s); partial results where possible |
| discovery timeout | `SEARXNG_TIMEOUT`; returns 502/504 only if no candidates |
| tier-1 timeout | per-page; timeout becomes snippet fallback |
| tier-2 | only `advanced`; browser breaker/tab pool bound concurrency |
| reranker down | BM25 fallback, health degraded, `X-Rerank-Engine: bm25` + `X-Rerank-Reason: tei_unavailable` |
| Redis down | cacheless; no 5xx |
| all pages fail | snippet-only results; never an empty 200 |

`X-Timing: cache=…;search=…;tier1=…;tier2=…;rerank=…;total=…` carries the
per-stage timings. Quality/latency measurements and the funnel methodology live
in `BENCHMARKS.md`.

## Source map

| path | responsibility |
|---|---|
| `internal/search/` | SearXNG client, dedupe, domain filter, engine selection |
| `internal/extract/` | uTLS fetcher, browser pool, readability, cleanup, chunking |
| `internal/rerank/` | chunks, TEI client, BM25 fallback, preselect, per-call provenance |
| `internal/api/handlers.go` | pipeline orchestration, cache, floors, backfill |
| `internal/api/ranking.go` | `X-Rerank-*` headers, candidate capture, GPU-vs-BM25 comparison |
| `internal/cache/` | LRU + Redis + single-flight |
