# Semantic layer (Exa facade)

`POST /exa/search` used to be the keyword engine with Exa's field names on top: a
client asking for `type: "neural"` got lexical ranking, which made the word
"neural" marketing. This layer gives the facade a real embedding signal and adds
`POST /exa/findSimilar` over an index of the pages this deployment has actually
fetched.

**Scope.** Embeddings are used on the Exa surface only. `POST /search` keeps its
cross-encoder ranking exactly as it was: a second ranking signal there would move
results that Tavily-compatible clients already depend on.

## Ranking

When `type` is `neural`, `auto` or `deep` and `SEMANTIC_ENABLED=true`:

1. The query and every candidate's `title + " " + snippet` are embedded in one
   batch.
2. Each candidate gets `semantic_score` = cosine similarity (0..1).
3. The response is ordered by
   `score := (1 - SEMANTIC_WEIGHT) * <existing lexical/rerank score> + SEMANTIC_WEIGHT * semantic_score`
   with a URL tie-break, so two runs over the same candidates return the same
   order.
4. The response reports which ranking ran in `resolvedSearchType`:
   `"neural"` or `"keyword"`.

`type: "lite"`/`"fast"`, and a request with no `type`, stay keyword-only and
report `resolvedSearchType: "keyword"` - `lite`/`fast` are Exa's latency modes,
and an omitted `type` keeps the behaviour existing clients rely on.

If the embeddings endpoint fails, the search still returns: it logs a warning,
keeps the lexical order and reports `resolvedSearchType: "keyword"`. Degrading is
always preferable to failing a search, and the response says which happened.

## `POST /exa/findSimilar`

```bash
curl -sS -X POST http://localhost:8080/exa/findSimilar \
  -H 'Content-Type: application/json' -H "x-api-key: $KEY" \
  -d '{"url":"https://kubernetes.io/docs/concepts/workloads/pods/probes/","numResults":5}'
```

```json
{"requestId":"…","results":[{"id":"https://…","url":"https://…","title":"…","score":0.41}],"costDollars":{"total":0}}
```

- Body: `{url}` or `{query}` (a `url` wins when both are sent), optional
  `numResults` 1–25, default 10.
- A `url` is answered from its own stored vector; the seed page is never returned
  as its own neighbour.
- A URL that was never fetched is `404` with
  `url not indexed yet; call /exa/contents first`. Neighbours are never invented.
- With `SEMANTIC_ENABLED=false` the endpoint answers `503` and names the switch.
- Lookups are local and free: the route does not charge credits.

## What is indexed, and when

A page enters the index when `/extract` or `/exa/contents` fetches it:
cleaned text (markdown as a fallback) plus the title, truncated to 8k characters,
stored as `url:<canonical-url>` with `{url, title}` metadata. Canonicalization
drops fragments, tracking parameters and `www.`, so one article is one entry.

- `SEMANTIC_INDEX_TTL` (24 h) bounds both the entry and the per-URL memory that
  stops the same page being embedded twice.
- `SEMANTIC_MAX_DOCS` (5000) bounds the index; past it the entry closest to
  expiry is evicted first.
- A second, smaller guard remembers recent **text** hashes (512 vectors, same
  TTL): the same article syndicated under two URLs, or the same query asked
  twice, costs one embeddings call instead of two. It lives in the process and
  is not persisted; after a restart the first query is re-embedded, which costs
  one call and changes no stored vector.
- Indexing never fails a request: an embedder timeout or a full index is logged
  at debug level and dropped.

## The vector store

`VECTOR_STORE` chooses where the index lives, behind `internal/vector.Store`:

| `VECTOR_STORE` | backend | survives a restart | needs |
|---|---|---|---|
| `memory` (default) | `vector.MemoryStore` | no | nothing |
| `file` | `vector.FileStore` | yes | `VECTOR_PATH` pointing at a writable file |

Both use the same code for TTL expiry, the `SEMANTIC_MAX_DOCS` bound, eviction
order and the cosine scan, so the backend changes durability and nothing about
the answers. Neither needs a service or a migration.

### `VECTOR_STORE=file`

- The whole index (vectors, metadata, expiry time and eviction order) is written
  as a gob snapshot to `VECTOR_PATH` through a temporary file and a rename. A
  reader therefore sees the previous snapshot or the new one, never a partial
  file, and a crash mid-write leaves an orphan `.tmp-*` file rather than a
  broken index.
- The snapshot is written synchronously on every `Put`, and eviction happens
  inside that same `Put`, so one write covers both. This is deliberate: the
  point of the backend is that a page indexed a second ago is still indexed
  after a crash, and a flush that happens "later" is missing exactly when it
  matters. The cost is a full rewrite bounded by `SEMANTIC_MAX_DOCS` (a full
  5000-document index of 1536-dimension vectors is roughly 30 MB), on top of the
  embeddings call the page already cost. A larger `SEMANTIC_MAX_DOCS` makes each
  write proportionally more expensive; if that is too much, `memory` is the
  alternative.
- On startup the snapshot is loaded, entries past their TTL are dropped (downtime
  is not a TTL extension) and the index is trimmed to `SEMANTIC_MAX_DOCS` if the
  bound was lowered. A missing file is a fresh index; the parent directory is
  created if needed.
- A corrupt, truncated or future-version file is a warning and a fresh index. The
  semantic index is a cache of pages this deployment fetched, not a system of
  record, and refusing to boot over a damaged cache would take the API down with
  it.
- If a write fails (read-only volume, deleted mount), `Put` reports the error and
  the vector stays live in memory: `findSimilar` keeps working for the life of
  the process, and the log says the page was not persisted.

### Multi-replica caveat

Even with `VECTOR_STORE=file`, the index is **per replica**. Each process writes
its own file, so:

- with `--scale api=3`, a `curl` to a replica that never fetched a URL gets the
  `404`, even when a sibling has it indexed;
- `SEMANTIC_MAX_DOCS` applies per replica;
- two processes must not share one `VECTOR_PATH`. Each rewrite replaces the whole
  file, so concurrent writers would interleave snapshots and lose entries. Give
  each replica its own file (one volume per pod), not one shared volume.

A shared index is what `internal/vector.Store` is for: `Put`, `Get`, `Search` and
`Len` are the whole surface, and a pgvector, Redis or Qdrant implementation
plugs in there without touching the handlers, the blend or the response fields.
That backend is deliberately **not** part of this change; there is no Postgres or
pgvector dependency in the module today.

## Embedders

| `EMBEDDINGS_URL` | embedder | semantics |
|---|---|---|
| empty | built-in `HashEmbedder`, 256 dimensions | lexical only |
| set | `POST <EMBEDDINGS_URL>/v1/embeddings`, OpenAI-compatible | real |

`HashEmbedder` hashes content words into 256 buckets (signed, L2-normalized,
stopwords dropped). It is deterministic and needs no network, which is why the
feature works offline and why the tests assert against it. **It is not a semantic
model**: synonyms score 0, and only word overlap counts. Do not treat an offline
deployment's `resolvedSearchType: "neural"` as evidence of meaning-based ranking;
set `EMBEDDINGS_URL` (and usually `EMBEDDINGS_API_KEY`) for that, and the startup
log says which embedder is active.

The HTTP embedder:

- sends at most **32 inputs per request** (`/v1/embeddings`, `model` from
  `EMBEDDINGS_MODEL`, bearer token when `EMBEDDINGS_API_KEY` is set), so a page
  fetch is one request and `/exa/search` is one batched request for the query and
  all candidates;
- gives up after **10 s** per request (`http.Client.Timeout`), while indexing a
  fetched page is capped at **3 s** so a slow endpoint cannot slow an
  `/extract`; a request's own deadline still applies on top for
  `/exa/search` and `/exa/findSimilar`;
- **latches the vector width** from the first successful response and rejects
  anything that disagrees, with an error naming both widths and
  `EMBEDDINGS_MODEL`. Cosine compares the overlapping prefix of two vectors, so
  a 1536-dimension query against 256-dimension pages would score as similar to
  everything: silently wrong instead of visibly broken. The same check rejects
  mixed widths inside one response. Pointing `EMBEDDINGS_MODEL` at a model with a
  different width therefore needs a fresh index: move `VECTOR_PATH` aside (or
  restart with `VECTOR_STORE=memory`). `/exa/search` degrades to lexical ranking
  on that error; `/exa/findSimilar` answers `502 semantic lookup failed`.

## Configuration

| variable | default | notes |
|---|---|---|
| `SEMANTIC_ENABLED` | `true` | off ⇒ keyword-only `/exa/search`, `503` on `/exa/findSimilar` |
| `EMBEDDINGS_URL` | empty | empty ⇒ offline hash embedder |
| `EMBEDDINGS_MODEL` | `text-embedding-3-small` | sent as `model` |
| `EMBEDDINGS_API_KEY` | empty | bearer token; never logged |
| `SEMANTIC_WEIGHT` | `0.35` | share of the blended score from cosine, 0..1 |
| `SEMANTIC_INDEX_TTL` | `24h` | entry lifetime and re-embed guard, `(0,720h]` |
| `SEMANTIC_MAX_DOCS` | `5000` | entries per replica, 1..1000000 |
| `VECTOR_STORE` | `memory` | `memory` or `file` |
| `VECTOR_PATH` | empty | gob snapshot path; required when `VECTOR_STORE=file`, must not be a directory |

Invalid values abort startup, like every other setting. The startup log line for
a file-backed index reports the path and how many entries were restored.
