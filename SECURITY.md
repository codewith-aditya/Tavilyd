# Security Policy

## Supported versions

| version | supported |
|---|---|
| `v1.x` (`release/v1`) | ✅ security fixes |
| `master` | ❌ experimental Phase 7 work; no security SLA |

Only the latest `v1.x` release receives security fixes. If you run a fork, you
own patching and deployment.

## Reporting a vulnerability

**Do not open a public GitHub issue for a security problem.**

Preferred: open a private GitHub Security Advisory:
https://github.com/codewith-aditya/tavilyd/security/advisories/new

Use the private advisory form; never paste production API keys, proxy
credentials or full page content into a public issue.

Please include:

- affected version/commit (`v1.0.0`, `release/v1`, or a commit SHA)
- endpoint and a minimal request (redact `Authorization` / `x-api-key`)
- expected vs actual behaviour, impact, and a reproduction
- relevant logs with secrets redacted, request id and `X-Timing`
- whether the issue is already public or exploited

## Response targets

| stage | target |
|---|---|
| acknowledgement | 72 hours |
| initial triage / severity | 7 days |
| fix or mitigation for critical/high | 30 days, best effort |
| coordinated disclosure | after a fix is released, by mutual agreement |

These are targets, not a commercial SLA. This is an independent project.

## In scope

- Authentication/authorization bypass, API-key handling, admin endpoints
- SSRF, DNS rebinding, redirect validation, private/metadata IP access
- Injection, path traversal, unsafe deserialization
- Secret leakage in logs, errors, metrics or container images
- Denial of service caused by a specific code defect (not raw volume)
- Container escape or privilege escalation in the shipped Compose stack
- Credit/quota bypass with concrete impact

## Out of scope

- Findings against third-party services (SearXNG, Tavily, Exa, Redis, the
  reranker runtime, NVIDIA, base images) without a demonstrated impact on this
  project
- Automated scanner output without a reproducible exploit
- Volumetric DDoS, physical access, social engineering, phishing
- Missing best-practice headers with no demonstrated impact
- Testing the hosted production deployment without written permission; use your
  own deployment or a local Compose stack

## Safe harbour

Good-faith research against your own deployment is welcome. Do not access,
modify, exfiltrate or retain other users' data; do not run destructive tests
against shared infrastructure; stop and report if you encounter real user data.
We will not pursue legal action for good-faith research that follows this
policy, and we will credit reporters who want attribution.

## Security design notes

- SSRF guard resolves DNS once, pins the validated IP, rejects private,
  loopback, link-local, CGNAT and cloud-metadata ranges, and re-validates every
  redirect.
- API keys are compared in constant time; optional DB keys are stored as
  HMAC-SHA256 with a server pepper and only a visible prefix (Phase 7).
- Per-key token-bucket rate limits, request body caps and a hard request
  deadline.
- The API runs as nonroot on distroless, read-only root filesystem, all
  capabilities dropped, `no-new-privileges`.
- Proxy credentials are redacted from logs; page bodies and query text are not
  written to any store by default (the caches keep extracted text, keyed by URL).
- Redis holds the search cache, the usage counters and - when managed keys are
  enabled - the key records. It is a cache by design, so its persistence
  (`appendonly`/RDB, or a managed instance with backups) is what decides whether a
  restart loses issued keys. There is no second system of record yet; that is the
  roadmap item that moves identity to Postgres.
- Key material never reaches Redis in a usable form: a managed key is stored as the
  first 16 hex characters of its SHA-256, which is also its id in `GET /keys`. A
  dump of the instance therefore cannot be replayed as a credential, and a key that
  is lost can only be revoked and reissued.
- `ADMIN_KEY` is a separate credential from every customer key: it is accepted only
  on `/keys` and rejected on every billable route, so a leaked `ADMIN_KEY` does not
  by itself allow searches under a customer's identity (and a leaked customer key
  cannot mint keys).

## Hardening checklist for operators

1. Set `API_KEY` and, if you use managed keys, `ADMIN_KEY` (16+ characters, and not
   one of your customer keys) from a secret manager; never commit `.env`. `ADMIN_KEY`
   unset is the safe default: the `/keys` routes are then not mounted at all.
2. Publish only the API port; keep SearXNG, Redis, Chromium, the reranker and the
   metrics/pprof listeners internal or on Tailscale.
3. Run behind TLS (Caddy/Traefik/Cloudflare) and restrict `/keys` and `/metrics` to
   your operator network; `/keys` answers only to `ADMIN_KEY`, but it needs no
   exposure to the internet.
4. Keep images pinned and rebuild on security releases; run `govulncheck` and image
   scanning in CI.
5. Back up Redis (or enable AOF/RDB) if you rely on managed keys, and bound its
   memory: without persistence a restart loses every issued key, and the only
   recovery is reissuing them.
6. Rotate keys after any suspected exposure: `DELETE /keys/{id}` revokes immediately
   on the replica that served it and within `KEY_CACHE_TTL` (default 30s) elsewhere,
   then `POST /keys` issues a replacement. Environment keys are rotated by editing
   `API_KEY` and restarting.
7. Keep `KEY_CRAWL_CONCURRENCY` and `RATE_LIMIT_*` sized for your host: they are the
   only thing between one credential and the whole fetch pool.

## License

Security reports and contributions are handled under the project's MIT license.
