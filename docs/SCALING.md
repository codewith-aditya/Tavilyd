# Running more than one replica

Everything needed for two or more API replicas is in place; this document says what
becomes shared, what stays per replica, and how to run and verify it.

## What is shared (Redis)

| thing | key | why it had to move |
|---|---|---|
| API keys | `apikeys:v1` (+ `apikeys:v1:seen`), or the `api_keys` table when `KEY_STORE=postgres` | a key issued on A must work on B, and identity must survive a cache wipe |
| rate limit bucket | `rl:v1:<hash>` | per-process buckets multiply the limit by the replica count |
| usage counters | `usage:v2*` | an invoice must not depend on which replica answered |
| search cache | `cache:*` | a cache hit on B for a query A already paid for |
| idempotency records | cache keys | a retry landing on another replica must replay |
| research jobs, results | `research:job:*` | polling must work from any replica |
| research backlog | `research:q:v1:<replica>` | a restart must not lose queued work |

## What stays per replica (and why that is fine)

| thing | consequence |
|---|---|
| in-process LRU (search) | a repeat query costs a Redis read on the "wrong" replica. Bounded by `CACHE_TTL`, no correctness issue |
| per-key crawl/map counter | `N` replicas allow `N × KEY_CRAWL_CONCURRENCY` simultaneous crawls. Raise awareness, not a bug: each replica still bounds its own share |
| research backlog | a job runs on the replica that accepted it (its SSE subscriber lives there). If that replica dies, a sibling adopts the id after ≤ ~25s |
| `/metrics` and pprof listeners | both bind `127.0.0.1:9090` / `:6060`. In containers that is fine (own namespace); on one host give each replica `METRICS_ADDR` / `PPROF_ADDR` |

## Docker Compose

The `edge` service is nginx and is the only thing that publishes a port:

```bash
docker compose up -d --build
docker compose up -d --scale api=3        # 3 replicas behind the edge
docker compose logs -f edge               # upstream_addr in the access log
```

`api` has no `container_name` and no published port on purpose: Compose refuses to
scale a service with either. Its healthcheck (`/server -healthcheck`) is what the
`depends_on` chain and `docker compose ps` read.

The edge config lives in `deploy/nginx/tavilyd-lb.conf`: `least_conn`, two failures
before a replica is marked down for 10s, `proxy_next_upstream` so a request that hits
a restarting replica is retried on the next one, keep-alive to the backends, and a
separate `/research` location with buffering off for SSE.

Without Docker, the same file works in a self-hosted nginx: replace the
`server api:8080 resolve` line with your addresses and drop the `resolver` line.

## Capacity notes

- A replica is CPU-bound on extraction and cleaning, and memory-bound on the caches.
  `mem_limit: 4g` is the shipped ceiling; measure before doubling it.
- The reranker and SearXNG are shared, so adding replicas multiplies *their* load too.
  `TEI_PARALLELISM` and `RERANK_BATCH_SIZE` are the per-replica knobs to revisit.
- Chromium tabs (`BROWSER_MAX_TABS`, default 8) are per replica as well.
- Each replica keeps its own research worker pool; `RESEARCH_QUEUE` is a per-replica
  depth cap, not a global one.

## Failover behaviour

| failure | what a client sees |
|---|---|
| replica restarting (graceful) | nothing: SIGTERM drains in-flight requests, the LB retries the few that arrive during the gap |
| replica killed hard | the LB retries onto a healthy replica once; SSE connections to the dead replica drop and the client reconnects |
| research job's replica dies | the job is adopted by a sibling after ≤ ~25s (liveness TTL + reclaim tick) and finishes there; `GET /research/{id}` reports it |
| Redis down | rate limiting and key lookup fail open/degrade as documented; research and usage writes error out |

## Verifying it yourself

```bash
# 1. two replicas on one host, one Redis
REPLICA_ID=A HTTP_ADDR=:18091 METRICS_ADDR=127.0.0.1:19091 ./server &
REPLICA_ID=B HTTP_ADDR=:18092 METRICS_ADDR=127.0.0.1:19092 ./server &
# 2. the edge config, with 127.0.0.1:18091 / :18092 as upstreams
nginx -c deploy/nginx/tavilyd-lb.conf
# 3. traffic splits, and stops splitting when one replica dies
for i in $(seq 20); do curl -s -o /dev/null localhost:8080/usage -H "Authorization: Bearer $KEY"; done
#    nginx access log: up=... alternating between the two addresses
kill %2                     # hard kill replica B
curl -s -o /dev/null -w '%{http_code}\n' localhost:8080/usage -H "Authorization: Bearer $KEY"   # 200, retried
```

## Verified with Docker Compose

The repository's own compose file, on Docker 29.10 / Compose v5.8.1, Windows + WSL2:

```bash
docker compose up -d --no-deps redis
docker compose up -d --no-deps --scale api=3 api     # tavilyd-api-1/2/3, all healthy
docker compose up -d --no-deps edge
```

`--no-deps` is what makes a cut-down stack possible: it skips SearXNG, the reranker
and the browser, so `api` starts without them. In that state `/health` answers 200
with those dependencies reported as down, and `/readyz` answers **503** - correctly,
because readiness means "I can serve searches", and it cannot. Bring the full stack up
(`docker compose up -d`) on a host with the GPU and the search sidecar.

Measured through the edge on that stack:

| check | result |
|---|---|
| `--scale api=3` | three containers created, all `healthy` (no `container_name`, no published port on `api`) |
| 12 requests | 4 / 4 / 4 across the three container IPs, from the edge access log |
| shared limit, burst 3 | 3 × 200 across three different containers, then 2 × 429 - one Redis bucket |
| `docker kill tavilyd-api-2` | 9 / 9 requests still 200, routed to the two survivors |
| edge access log | JSON lines with `upstream`, `rt` and the forwarded request id, so a retry shows as `"10.0.0.5:8080, 10.0.0.4:8080"` |

Stop a scaled stack with `docker compose down` (or `--scale api=1` to shrink it).

Recorded results on this workstation (two replicas, nginx 1.29, shared Redis):
20 requests split 10/10; with `RATE_LIMIT_BACKEND=redis` and `burst=3` the fourth
request was refused no matter which replica answered; a research job created on
replica B was polled through the load balancer while replica A answered half the
polls and completed normally; after `taskkill` on replica B, 10 of 10 requests
returned 200 (nginx logged `up=127.0.0.1:18092,` for the two that were retried) and
then stopped selecting the dead replica at all.
