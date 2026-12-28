# Semantic layer (Exa facade)

`POST /exa/search` used to be the keyword engine with Exa's field names on top: a
client asking for `type: "neural"` got lexical ranking, which made the word
"neural" marketing. This layer gives the facade a real embedding signal and adds
`POST /exa/findSimilar` over an index of the pages this process has actually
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
- Indexing never fails a request: an embedder timeout or a full index is logged
  at debug level and dropped.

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

The HTTP embedder batches 32 inputs per call, sends the model name, uses a bearer
token when a key is configured, and gives up after 10 s.

## Limitation: the index is per replica

The index lives in this process's memory (`internal/vector.MemoryStore`). It is
not shared and not persisted:

- a restart empties it;
- with `--scale api=3`, `curl` to a replica that never fetched a URL gets the
  `404`, even when a sibling has it indexed;
- `SEMANTIC_MAX_DOCS` applies per replica.

This is a deliberate P0 trade-off, not an oversight: the interface
(`internal/vector.Store`) is the seam, and P1 can put pgvector, Redis or Qdrant
behind it without touching the handlers. Until then, `/exa/findSimilar` is exact
about what it knows and says nothing about what it does not.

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

Invalid values abort startup, like every other setting.
