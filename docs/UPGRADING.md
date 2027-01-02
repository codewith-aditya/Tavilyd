# Upgrading tavilyd

This page is for an existing installation. A `git clone` is a snapshot: it does
**not** update itself, and a running Compose stack does not pull new code on
restart. Upgrading is an explicit operation.

## Quick path (git checkout + Compose)

```bash
cd tavilyd
scripts/upgrade.sh --check          # preflight only
scripts/upgrade.sh --dry-run        # show the plan
scripts/upgrade.sh --yes            # backup, pull, build, up, health check
```

The two-container BM25 profile:

```bash
scripts/upgrade.sh --minimal --yes
```

The script refuses a dirty worktree unless `--allow-dirty` is passed, backs up
what it can find, and prints the previous commit so a failed upgrade can be
rolled back.

## What the script does

1. Preflight: git checkout, Docker/Compose, compose file, `.env`,
   `TAVILYD_VERSION`, dirty-worktree check.
2. Backup into `backups/upgrade-<UTC>/`:
   - `.env`
   - `docker-compose.yml`, `docker-compose.minimal.yml`, `.env.example`
   - `INDEX_PATH` and `VECTOR_PATH` files when configured and present
   - Redis `dump.rdb` via `SAVE` + `docker cp` when the `redis` service is
     running (API keys, usage, research queue, snapshots)
   - the previous commit hash
3. `git pull --ff-only` (skip with `--skip-pull`).
4. `docker compose build`.
5. `docker compose up -d`.
6. `GET /livez` (up to 60 s) and `GET /health`; failures print the rollback
   command.

It does **not** edit `.env`, migrate a database, or silently change a pinned
tag. Review the warnings it prints.

### Options

| option | meaning |
|---|---|
| `--check` | preflight only; changes nothing |
| `--dry-run` | print the plan; changes nothing |
| `--yes`, `-y` | do not prompt |
| `--minimal` | use `docker-compose.minimal.yml` |
| `--file FILE` | explicit compose file |
| `--allow-dirty` | allow uncommitted changes (pull may fail) |
| `--skip-pull` | rebuild the current checkout |
| `--no-health` | skip the post-upgrade probes |
| `--backup-only` | take the backup and exit without pulling/building |
| `--backup-dir DIR` | custom backup directory |

## Manual upgrade

Use this when the script does not fit (binary install, custom layout, or a
managed database).

```bash
cd tavilyd
git status                    # commit or stash local changes
git pull --ff-only
git log --oneline -1
docker compose build
docker compose up -d
curl -s localhost:8080/livez
curl -s localhost:8080/health
```

If the clone is pinned to a tag:

```bash
git fetch --tags
git checkout v1.3.0
docker compose up -d --build
```

For the minimal profile, replace `docker-compose.yml` with
`docker-compose.minimal.yml` in both the build and up commands.

## Check the version

```bash
curl -s localhost:8080/health | jq -r '.version'
```

The compose image tag is `tavilyd:${TAVILYD_VERSION}`. If `.env` still says
`TAVILYD_VERSION=1.0.0`, update it to `1.3.0` so the tag matches the checkout.
The script warns about this but does not edit `.env`.

## Backups

The minimum safe backup before any upgrade:

```bash
# Redis: keys, usage, research queue, snapshots
docker exec tavilyd-redis redis-cli SAVE
# copy the Redis volume or dump.rdb

# local corpus / semantic snapshot, if enabled
cp "$INDEX_PATH"  backup-index.gob
cp "$VECTOR_PATH" backup-vectors.gob

# configuration
cp .env backup.env
```

A managed Redis or Postgres (`KEY_STORE=postgres`) should use its own snapshot
mechanism; this script only handles the single-node Compose services.

## Compatibility

- tavilyd keeps the Tavily wire shape across 1.x; additions are new fields or
  new opt-in routes.
- v1.0.1 → v1.2.0 added snapshots with stable UIDs, the local index, the
  semantic file store, screenshots, PDF extraction, ranking provenance and the
  two-container profile.
- v1.2.0 → v1.3.0 adds `/news`, `session_id`, `cmd/chatproxy`, `/images` and
  `tavily-search-images`. Existing clients keep working.
- New optional environment variables: `RERANK_PROVIDER` (`tei` by default,
  `none` for BM25), `PDF_*`, `SCREENSHOT_*`, `INDEX_*`, `VECTOR_STORE`,
  `RESEARCH_SYNTHESIS_TIMEOUT`, `LLM_TIMEOUT` (now 180 s).
- Review `.env.example` against your `.env`; missing optional values fall back
  to defaults.
- A dirty Compose file or `.env` can make `git pull` conflict. Back up, then
  merge manually; do not use `git reset --hard` on a file you edited without a
  copy.

## Auto-update?

There is no built-in auto-updater, and none is recommended for a stateful
service.

| option | reality |
|---|---|
| Watchtower | only useful with prebuilt images; it will not rebuild a local `build:` API |
| cron `git pull && docker compose up -d --build` | can break production; no backup or health gate |
| GitHub Watch → Releases | notification only |
| this script | explicit, backed up, health-gated |

If you want scheduled upgrades, run the script with `--yes` from a timer only
after you have tested the release in staging. Keep the previous image/commit and
a Redis backup.

## Windows

The script is Bash. On Windows use **Git Bash** or **WSL2** from the repository
root:

```bash
scripts/upgrade.sh --check
scripts/upgrade.sh --yes
```

If you run the server as a downloaded `.exe` (not a git checkout), replace the
binary instead:

1. Download `tavilyd_<version>_windows_amd64.exe` from the release.
2. Stop the service.
3. Replace the existing binary, keeping a copy of the old one.
4. Start the service and check `/health`.

The MCP adapter is a separate binary (`tavilyd-mcp_<version>_windows_amd64.exe`);
replace it too when you use MCP.

## Rollback

The script prints the previous commit. If the upgrade fails:

```bash
git reset --hard <previous-commit>
docker compose up -d --build
```

Restore `.env`, the Redis dump and any `INDEX_PATH`/`VECTOR_PATH` files from the
backup directory if the failure touched them. Do not restore a Redis dump into a
different tavilyd version without checking the release notes.

## Troubleshooting

| symptom | action |
|---|---|
| `git pull` refuses: local changes | commit/stash, or `--allow-dirty` only if you know the merge is safe |
| `/livez` never passes | `docker compose logs api`; check port `PUBLISH_PORT` and `.env` |
| `/health` is degraded | inspect the dependency in the JSON; SearXNG/reranker/browser may be optional |
| SearXNG returns 403 for `format=json` | mount the repository `searxng/` config; see `docs/minimal.md` |
| wrong version after upgrade | update `TAVILYD_VERSION` in `.env` and rebuild |
| Redis dump missing | back up the Redis volume directly; the container name varies |

## Related

- [Minimal setup](minimal.md) — two containers, no Redis/GPU/Chromium
- [Deployment state](STATE.md) — every env var, defaults and known traps
- [Scaling](SCALING.md) — shared vs per-process state
- [Changelog](../CHANGELOG.md) — what changed in each release
