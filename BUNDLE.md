# tavilyd — full working bundle

This bundle contains the complete v1 API source, the static site (published to
GitHub Pages), docs, benchmarks, tests, Docker assets and the MCP adapter.

## Contents

| path | what |
|---|---|
| `cmd/` | `server` (API), `mcp` (stdio + HTTP MCP adapter), `proxyrelay` (egress relay) |
| `internal/` | search, extract, rerank, cache, security, llm, research, proxy, usage |
| `reranker-gpu/` | PyTorch bge-reranker-v2-m3 sidecar (TEI-compatible `/rerank`) |
| `searxng/` | SearXNG settings + proxy entrypoint |
| `site/` | website: landing, docs, API, MCP, status, privacy, terms |
| `docs/` | architecture, MCP, GPU/CPU, database, state, runbooks |
| `bench/` | committed benchmark and sanitized quality-eval data |
| `scripts/` | eval, bench, backup and drill helpers |
| `docker-compose*.yml` | full stack and CPU-reranker override |
| `Dockerfile*` | static API + proxy relay images |
| `README.md`, `ARCHITECTURE.md`, `BENCHMARKS.md`, `DOCS.md`, `SECURITY.md` | product docs |
| `CONTRIBUTING.md`, `LICENSE` | contribution guide + MIT license |

Secrets are **not** included. Start from `.env.example`; `.env`, proxy URLs and
credentials were excluded.

## API quickstart

```bash
cp .env.example .env
# set SEARXNG_SECRET and API_KEY
docker compose up -d --build
docker compose ps
curl -sS http://localhost:8080/health | python3 -m json.tool
```

## Website

The frontend is static, no build step. It is published to GitHub Pages by
`.github/workflows/site.yml` on every push that touches `site/`:

<https://codewith-aditya.github.io/tavilyd/>

To self-host a copy instead, sync the directory into a webroot:

```bash
rsync -az --delete site/ /var/www/tavilyd/
chown -R www-data:www-data /var/www/tavilyd
```

Use `site/nginx.snippet.conf` inside the HTTPS server block. Static pages are
served from the webroot; `/search`, `/extract`, `/exa/*`, `/research`, `/health`
and the other API paths are proxied to the Go API. `/health` remains JSON; the
site fetches it client-side.

## MCP

```bash
go build -o bin/mcp ./cmd/mcp
MCP_API_URL=http://127.0.0.1:8080 MCP_API_KEY=<API_KEY> ./bin/mcp
```

`docs/mcp.md` has Claude Code, Hermes and HTTP setup; the working GIF is in
`site/assets/mcp-demo-video.gif` and `docs/assets/mcp-demo-video.gif`.

## Version

Built from `release/v1` at commit `4a363e9` (v1.0.0), 2026-11-28.
