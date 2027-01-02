# Minimal setup (BM25 only)

Two containers, no GPU and no Redis:

```
client -> api (:8080) -> searxng (:8080, internal)
```

This is the smallest stack that serves `POST /search`. It is for a laptop, a
small VM, or a first look at the API. The [full Compose stack](../README.md#quick-start)
adds the cross-encoder reranker, Redis, API-key management, Chromium and
research.

## Quick start

```bash
docker compose -f docker-compose.minimal.yml up -d
curl -s localhost:8080/livez
curl -s localhost:8080/search \
  -H 'Content-Type: application/json' \
  -d '{"query":"go context cancellation","max_results":3}'
```

Both stacks publish `8080`. Stop the full stack first, or set `PUBLISH_PORT`:

```bash
PUBLISH_PORT=8081 docker compose -f docker-compose.minimal.yml up -d
```

Compose reads only `API_KEY`, `SEARXNG_SECRET`, `PUBLISH_PORT` and
`TAVILYD_VERSION` from the shell or a local `.env`. Every other setting is fixed
by the file, so a full-stack `.env` cannot pull the stripped services back in.

## Authentication

The API is unauthenticated until `API_KEY` is set:

```bash
API_KEY=$(openssl rand -hex 24) \
  docker compose -f docker-compose.minimal.yml up -d

curl -s localhost:8080/search \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"query":"go context cancellation","max_results":3}'
```

`API_KEY` is a static shared secret. Rotating it means restarting the container.
There is no `/keys` surface: `ADMIN_KEY` is deliberately empty, so no key can be
issued or revoked in this profile.

## What this profile does

| Component | Behaviour |
|---|---|
| `POST /search` | works, BM25-ranked, Tavily-compatible response |
| `POST /extract` | works for HTML/text/PDF; no browser tier |
| `POST /map`, `/crawl` | work over plain HTTP; JS-only pages are not rendered |
| snapshots | work in-process; `snapshot_uid` and `X-Snapshot-UID` are returned, but the metadata/payload cache is lost on restart (no Redis) |
| `X-Rerank-*` | `bm25` / `true` / `tei_disabled` |
| `debug_ranking` | admin credential is not mounted, so it is unavailable |
| cache | per-process LRU only; nothing survives a restart |
| rate limit | per-process token bucket (`RATE_LIMIT_BACKEND=local`) |

## What it deliberately does not do

- **No cross-encoder.** `RERANK_PROVIDER=none` builds no TEI client, so no
  request pays a dial timeout for a reranker that is not there. Expect lower
  precision on semantically worded queries.
- **No key management or revocation.** `ADMIN_KEY` is empty; `POST /keys` is not
  mounted. Use `API_KEY` for a single shared secret.
- **No Redis.** Caching is the in-process LRU; `GET /usage`, credit counters and
  feedback storage have no backing store and answer `503`. The durable research
  queue is not available. Snapshot metadata and replay payloads live only in
  that LRU, so they do not survive a restart.
- **No browser.** `BROWSER_URL=off` and `BROWSE_ENABLED=off`; pages that build
  their content with JavaScript are fetched as plain HTTP.
- **No screenshots or semantic layer.** `SCREENSHOT_ENABLED=off` and
  `SEMANTIC_ENABLED=off`; `/screenshot` and `/exa/findSimilar` answer `503`.
- **No research or answers.** `RESEARCH_ENABLED=false` and no LLM; `/research`
  answers `503`, `include_answer` returns `X-Answer-Status: unavailable`.
- **Single replica.** Do not `--scale api` on this file: the rate limiter and
  cache are per process. Use the full stack when you need shared state.

## Health

`/livez` is the liveness probe and the Compose healthcheck. It stays `200` when
Redis is absent.

`/health` is intentionally honest:

```json
{
  "status": "down",
  "dependencies": {
    "redis": {"status": "down"},
    "searxng": {"status": "ok"},
    "reranker": {"status": "degraded"},
    "browser": {"status": "degraded"}
  }
}
```

`down` here means "some optional component is absent", not "the API cannot
serve". Use `/livez` for orchestration and `/health` for the dependency view.

## Configuration

| Variable | Default in this file | Notes |
|---|---|---|
| `PUBLISH_PORT` | `8080` | host port |
| `API_KEY` | empty | static bearer token; empty means no auth |
| `SEARXNG_SECRET` | fixed dev secret | set a random value outside localhost |
| `TAVILYD_VERSION` | `1.3.0` | image tag |
| `RERANK_PROVIDER` | `none` | fixed; no reranker container |
| `REDIS_URL` | unreachable `redis:6379` | parsed but never answered; cacheless |
| `SNAPSHOT_TTL` | server default | snapshot payload and UID TTL |

## Troubleshooting

### `502 Upstream search service unavailable`

SearXNG is reachable but the API's JSON request was refused. The common cause is
a SearXNG instance that does not enable the JSON format:

```bash
curl -s -o /dev/null -w '%{http_code}\n' \
  'http://127.0.0.1:8082/search?q=test&format=json'
```

`403` means JSON is disabled. This Compose file mounts `./searxng`, whose
`settings.yml` contains:

```yaml
search:
  formats:
    - html
    - json
```

Do not run the Stock SearXNG image without that mount and expect the API to work.

### `401 Unauthorized`

`API_KEY` is set (possibly from a full-stack `.env`) but the request has no
bearer token. Send `Authorization: Bearer <API_KEY>` or unset `API_KEY`.

### Port already allocated

The full stack and this profile both default to `8080`. Stop one, or:

```bash
PUBLISH_PORT=8081 docker compose -f docker-compose.minimal.yml up -d
```

### Search returns one result

BM25's lexical score is squashed and floored; with no reranker, short or tied
pages can fall below the result floor. This is the documented trade-off of the
BM25-only profile, not a discovery failure. Use the full stack when ranking
quality matters.

## Sizing

| Load | CPU | RAM | Notes |
|---|---:|---:|---|
| personal / demo | 2 vCPU | 2 GB | HTTP-only, no browser |
| small team | 4 vCPU | 4 GB | add `API_KEY`, keep one replica |

The API container has a `2g` memory limit in the Compose file. Raise it if you
crawl at volume or enable PDF extraction on large documents.
