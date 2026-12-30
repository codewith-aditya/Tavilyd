# Local index (opt-in corpus)

A repeated query should not have to leave the box twice. `INDEX_ENABLED=on`
turns on a small, local, full-text index over pages an operator has seeded: a
`POST /search` that sends `"index_only": true` is answered from that corpus by
BM25, with no SearXNG call at all.

**It is not a web index.** It contains exactly the URLs that were seeded through
`POST /index` - no crawler, no discovery, no freshness pass, no ranking model.
If a page is not in the corpus, an `index_only` search does not find it and does
not quietly fall back to the public engines. That is the point: the answer is
reproducible, local, and costs no third-party request.

| Piece | Value |
|---|---|
| Ranking | BM25, `k1=1.2`, `b=0.75`, over an in-memory inverted index |
| Analysis | lowercase, stopwords removed, letters/digits/combining marks kept (`Café`, `Привет`, `搜索引擎` stay one term) |
| Storage | gob file at `INDEX_PATH`, replaced atomically (temporary file + rename) |
| Scope | one process; the file is process-local, not a shared database |
| Default state | off |

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `INDEX_ENABLED` | `off` | Mounts the index routes and answers `index_only` from the corpus |
| `INDEX_PATH` | empty | gob file. Required when enabled; created on the first seed |
| `INDEX_MAX_PAGES` | `50000` | Stored pages, `100`-`1000000`. The oldest by fetch time is evicted first |

Startup validation is deliberately strict about the enabled case only: with
`INDEX_ENABLED=on`, `INDEX_PATH` is required and its directory must exist and be
writable, because an index that silently fails to save loses every seed on the
next restart. A leftover `INDEX_PATH` with the feature off is ignored.

```bash
# .env
INDEX_ENABLED=on
INDEX_PATH=/data/index.gob
INDEX_MAX_PAGES=50000
ADMIN_KEY=<at least 16 characters>   # required to seed: the routes are admin-only
```

The default compose `api` container runs with `read_only: true` and only `/tmp`
as tmpfs, so enabling the index there needs a writable volume:

```yaml
  api:
    volumes:
      - index-data:/data
```

Without a volume, `INDEX_PATH=/tmp/index.gob` starts but loses the corpus when
the container is recreated.

## Seeding

`POST /index` fetches each URL through the same extractor as `/extract` (SSRF
guard included), stores the cleaned text, and saves the file before answering.
It is guarded by `ADMIN_KEY`, like `/keys`: seeding decides what every later
local answer can contain.

```bash
curl -sS -X POST http://localhost:8080/index \
  -H "Authorization: Bearer $ADMIN_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"urls":["https://kubernetes.io/docs/concepts/workloads/pods/probes/",
               "https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/"]}'
```

```json
{"indexed":2,"failed":[]}
```

- Body: `{"urls":[...]}`, 1-20 absolute `http(s)` URLs, duplicates removed. A
  bare string is accepted too, like `/extract`.
- `201` means the pages are in memory **and** the file was written. The one
  exception is a batch where every URL failed: nothing changed, `indexed` is 0
  and `failed` explains each one.
- Per-URL failures do not fail the request: they land in `failed` with the same
  sanitized reason `/extract` uses, and the successful pages are still stored.
- Re-seeding a URL replaces its document (URLs are compared after
  canonicalization, so a `www.` alias, a trailing slash or `utm_*` parameters all
  mean the same page).
- `?nocache=1` bypasses the page cache, for when a page changed recently.
- Each page contributes at most 8,000 characters of text to the index, and the
  whole request has a 25 s budget.

`GET /index/stats` needs no credential: it exposes counters, never text.

```bash
curl -sS http://localhost:8080/index/stats
# {"docs":2,"terms":1184,"domains":1,"bytes":48213,"path":"/data/index.gob"}
```

`bytes` is an estimate of the heap the index holds (stored text plus fixed
per-document and per-posting overhead), useful as a capacity signal rather than
an exact accounting.

## Querying

```bash
curl -sS -X POST http://localhost:8080/search \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"query":"readiness probe failureThreshold","index_only":true,"max_results":5}'
```

```json
{
  "query": "readiness probe failureThreshold",
  "images": [],
  "results": [
    {"id":"1a2b3c-01","title":"Configure liveness, readiness and startup probes","url":"https://…","content":"…","score":6.42}
  ],
  "response_time": 0.001,
  "request_id": "…"
}
```

- `X-Search-Source: index` on every `index_only` answer.
- Zero hits is a normal `200` with `"results": []`. There is no fallback to
  discovery - not on an empty corpus, not on a failed one.
- With `INDEX_ENABLED=off`, `index_only` is still a valid request: it answers
  `200` with an empty list and `X-Search-Source: disabled`, so a client can tell
  "nothing matched" from "this deployment has no index".
- `content` is the first ~600 characters of the stored page: enough to render a
  result list, not a substitute for `/extract`.
- `score` is raw BM25: higher is better, comparable within one response, and
  **not** the 0-1 relevance Tavily's discovery path reports.
- Auth, quota, validation and credits are unchanged: the request costs the same
  as any other search (2 credits for `search_depth: "advanced"`), and the same
  `401`/`400`/`402` rules apply.
- `include_domains`, `exclude_domains`, `time_range` and `topic` are **not**
  applied to the local corpus. `stream: true` and `search_depth: "snapshot"` are
  rejected with a `400`: there is nothing to stream and nothing to replay.

## Forgetting a page

```bash
curl -sS -X DELETE "http://localhost:8080/index?url=https://example.com/old-post" \
  -H "Authorization: Bearer $ADMIN_KEY"
# 204, or 404 when the URL is not indexed
```

The file is saved after a removal, so a restart does not bring the page back.

## Persistence and operations

- `Save` writes a temporary file in the same directory and renames it over the
  target: a reader sees the old file or the new one, never a half-written one.
  Seeds save immediately; shutdown saves once more.
- A file that cannot be decoded is logged as a warning and the service starts
  with an empty index. It never fails startup: a corrupt cache is not worth an
  outage, and re-seeding is one request. A format-version bump behaves the same
  way.
- One process per file. Two replicas must not share one path: the last writer
  wins and the other replica's seeds disappear. Give each replica its own file
  and seed it, or keep a single replica for the index.
- Back up by copying the file; reset by deleting it. `GET /index/stats` reports
  the path actually in use.
- Memory is bounded by `INDEX_MAX_PAGES` × (8,000 characters + bookkeeping). At
  the default 50,000 pages assume a few hundred MB; lower the cap if the
  container limit is smaller.

## What it is not

- Not a substitute for SearXNG: it has no discovery, so it cannot answer a
  question about the open web.
- No freshness: a page is as current as the last seed. There is no TTL, no
  re-fetch schedule, no `max_age_hours`.
- No stemming, no synonyms, no phrase or boolean operators: exact terms and
  BM25. A query that is only stopwords ("the of and") returns nothing.
- English stopword list; other languages keep their function words, which BM25's
  IDF discounts anyway.
- No per-document access control. Everything indexed is answerable to every
  caller who can search, so never seed a page that only some callers may see.

### Seeding depth

`POST /index` accepts `"depth": "basic"` (default) or `"advanced"`. Basic uses the
HTTP tier, which is one fetch per page; it does not execute JavaScript, so an SPA
contributes only its static shell. Advanced goes through the browser tier (the
same Chromium and SSRF rules as `/extract`) and is the right choice when the text
only exists after hydration. Advanced is slower and bounded by `BATCH`/browser
concurrency, so seed those pages once rather than on every deploy.
