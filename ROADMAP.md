# Roadmap

How this project grows from "works in production" to "operable by a team", one
independently shippable step at a time. Nothing here is a rewrite: every item is a
small change on top of the current design.

Ordering principle: **money and isolation first, availability second, compliance
last.** A compliance paper over a system that cannot revoke a key is worth nothing.

## Delivered since 1.1.1

These came from operating the deployment rather than from the phases below:

- per-key rate limits at creation (`rate_limit_rps`, `rate_limit_burst`),
- structured extraction (`format: json` plus a caller-supplied schema),
- the semantic Exa layer (embedding blend, `semantic_score`, `/exa/findSimilar`).

The unchecked Phase 3 and Phase 4 items are still the next steps: SLOs and
dashboards, runbooks, a secret store, an append-only audit log, then Postgres for
audit and a regional failover.

## Phase 1 — keys and billing

Keys currently live in `API_KEY`, so onboarding a customer means editing an env
file and restarting. That is the first thing to fix because everything else
(quotas, audit, billing) needs a key that exists as data.

| | item | why |
|---|---|---|
| [x] | `POST /keys`, `GET /keys`, `DELETE /keys/{id}` — hashed at rest in Redis, `API_KEY` stays as the bootstrap key | a new customer without a restart |
| [x] | `GET /usage?format=csv` (+ `from`/`to` range with a total row) | the monthly buckets already exist; an invoice needs an export |
| [x] | per-key concurrency cap for `/crawl` and `/map` (`KEY_CRAWL_CONCURRENCY`) | one caller must not consume the whole fetch pool |

## Phase 2 — blast radius

These are the prerequisites for running more than one API replica.

| | item | why |
|---|---|---|
| [x] | distributed rate limiting (`RATE_LIMIT_BACKEND=redis`, shared token bucket) | today's token bucket is per process: two replicas double every limit |
| [x] | move the research job queue into Redis (per-replica lists + liveness + reclaim) | `research.Manager` keeps jobs in memory, so a restart loses queued work and a second replica cannot serve it |
| [x] | request contexts must not derive from the signal context | today `SIGTERM` cancels in-flight requests instead of draining them |
| [x] | Evict completed research jobs | the in-memory map only grows; `RESEARCH_RESULT_TTL` expires Redis, not the heap |

## Phase 3 — operability

| | item | why |
|---|---|---|
| [ ] | SLOs and dashboards: p50/p95 per route, reranker backend ratio, error budget; alerts on `outcome=server_error` and Redis down | "it has not fallen over" becomes a measurement instead of a feeling |
| [ ] | `docs/runbooks/`: Redis down, reranker down, proxy pool exhausted, quota spike, key leak | the answer must not live in one person's head |
| [ ] | secrets from a real secret store (Vault, SOPS, Docker secrets); `.env` for development only | env files travel into backups and screenshots |
| [ ] | append-only audit log: key created/revoked, quota changed, admin actions | the first thing any review asks for |

## Phase 4 — scale and availability

| | item | why |
|---|---|---|
| [x] | two or more API replicas behind a load balancer (`edge` nginx, `--scale api=N`) | only sane after Phase 2 |
| [ ] | Postgres for **audit** (`api_keys` already lives there with `KEY_STORE=postgres`) | Redis is a cache; it should not be the system of record for identity |
| [ ] | regional deployment with a health-based failover | latency and blast radius, not vanity |

## Deliberately deferred

- **SOC 2, DPA templates, multi-region, blue-green deploys** — all of them assume
  the items above. Doing compliance before key management produces paperwork, not
  a safer product.
- **A second search engine cluster** — the current rotation plus cooldown handles
  engine outages already; more engines is a quality argument, not an availability
  one.
- **A dashboard UI** — customers use the SDKs; the static site is marketing.

## Status of the unglamorous work

Not on the roadmap because it is already done, and it is what makes the items above
tractable: request IDs and structured failure logs, per-key usage counters,
idempotent retries, monthly billing windows, cached answers, the SSRF guard, the
degradation matrix, and a release pipeline that refuses to publish a red tree.

## Proposing changes

Open an issue with the problem first, not the solution. A roadmap item is accepted
when it names the failure it prevents and the smallest change that prevents it.
