#!/usr/bin/env bash
#
# Upgrade a git-checkout deployment of tavilyd safely.
#
#   scripts/upgrade.sh --check           # preflight only, no changes
#   scripts/upgrade.sh --dry-run         # show the plan, no changes
#   scripts/upgrade.sh --yes             # full stack: backup, pull, build, up, health
#   scripts/upgrade.sh --minimal --yes   # the two-container BM25 profile
#
# The script never edits .env. It backs up the files it can find, refuses a
# dirty worktree unless --allow-dirty is passed, and prints the previous commit
# so a failed upgrade can be rolled back.
set -euo pipefail

cd "$(dirname "$0")/.."

YES=0
CHECK=0
DRY_RUN=0
MINIMAL=0
ALLOW_DIRTY=0
SKIP_PULL=0
NO_HEALTH=0
BACKUP_ONLY=0
COMPOSE_FILE=""
BACKUP_DIR=""

usage() {
  sed -n '3,20p' "$0" | sed 's/^# \{0,1\}//'
  cat <<'EOF'

Options:
  -y, --yes             do not prompt before changing anything
      --check           preflight only: git, docker, compose, .env
      --dry-run         print the plan and exit without changing anything
      --minimal         use docker-compose.minimal.yml (api + searxng)
  -f, --file FILE       explicit compose file
      --allow-dirty     allow a worktree with local changes (pull may fail)
      --skip-pull       build and restart the current checkout
      --no-health       skip the post-upgrade /livez and /health probes
      --backup-only     take the backup and exit; do not pull/build/up
      --backup-dir DIR  backup directory (default: backups/upgrade-<UTC>)
  -h, --help            this text
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    -y|--yes) YES=1 ;;
    --check) CHECK=1 ;;
    --dry-run) DRY_RUN=1 ;;
    --minimal) MINIMAL=1 ;;
    --allow-dirty) ALLOW_DIRTY=1 ;;
    --skip-pull) SKIP_PULL=1 ;;
    --no-health) NO_HEALTH=1 ;;
    --backup-only) BACKUP_ONLY=1 ;;
    -f|--file)
      [ $# -ge 2 ] || { echo "error: $1 needs a value" >&2; exit 2; }
      COMPOSE_FILE="$2"; shift ;;
    --backup-dir)
      [ $# -ge 2 ] || { echo "error: $1 needs a value" >&2; exit 2; }
      BACKUP_DIR="$2"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "error: unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
  shift
done

info() { printf '\033[36m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[33m warn:\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

[ -d .git ] || die "not a git checkout: run this from the repository root"
command -v git >/dev/null 2>&1 || die "git is required"
command -v docker >/dev/null 2>&1 || die "docker is required"
command -v curl >/dev/null 2>&1 || die "curl is required for the health probe"

if docker compose version >/dev/null 2>&1; then
  DC=(docker compose)
elif command -v docker-compose >/dev/null 2>&1; then
  DC=(docker-compose)
else
  die "neither 'docker compose' nor 'docker-compose' is available"
fi

if [ -z "$COMPOSE_FILE" ]; then
  if [ "$MINIMAL" = 1 ]; then
    COMPOSE_FILE="docker-compose.minimal.yml"
  else
    COMPOSE_FILE="docker-compose.yml"
  fi
fi
[ -f "$COMPOSE_FILE" ] || die "compose file not found: $COMPOSE_FILE"
DC+=(-f "$COMPOSE_FILE")

BRANCH="$(git rev-parse --abbrev-ref HEAD)"
PREV="$(git rev-parse HEAD)"
PREV_SHORT="$(git rev-parse --short HEAD)"
DIRTY="$(git status --porcelain)"

info "repository: $(pwd)"
info "branch:     $BRANCH @ $PREV_SHORT"
info "compose:    $COMPOSE_FILE"
info "services:   $("${DC[@]}" config --services 2>/dev/null | tr '\n' ' ' || true)"

if [ -n "$DIRTY" ]; then
  if [ "$ALLOW_DIRTY" != 1 ]; then
    printf '%s\n' "$DIRTY" | sed 's/^/  /' >&2
    die "worktree is dirty; commit/stash it, or pass --allow-dirty"
  fi
  warn "worktree is dirty; git pull may fail (--allow-dirty)"
fi

[ -f .env ] || warn ".env is missing; compose will use defaults and may refuse required secrets"
if [ -f .env ] && grep -q '^TAVILYD_VERSION=' .env; then
  ENV_VERSION="$(grep '^TAVILYD_VERSION=' .env | tail -1 | cut -d= -f2- | tr -d '\r')"
  info "TAVILYD_VERSION in .env: $ENV_VERSION"
  if [ "$ENV_VERSION" != "1.2.0" ]; then
    warn "update TAVILYD_VERSION=1.2.0 in .env so the image tag matches the checkout"
  fi
fi

if [ "$CHECK" = 1 ]; then
  info "preflight ok; no changes made"
  exit 0
fi

TS="$(date -u +%Y%m%dT%H%M%SZ)"
if [ -z "$BACKUP_DIR" ]; then
  BACKUP_DIR="backups/upgrade-$TS"
fi

if [ "$DRY_RUN" = 1 ]; then
  cat <<EOF

Plan:
  1. back up .env, compose files, Redis dump, INDEX_PATH/VECTOR_PATH to:
       $BACKUP_DIR
  2. git pull --ff-only$([ "$SKIP_PULL" = 1 ] && echo ' (skipped)')
  3. ${DC[*]} build
  4. ${DC[*]} up -d
  5. probe /livez and /health

No changes made (--dry-run).
EOF
  exit 0
fi

if [ "$YES" != 1 ]; then
  printf 'Continue with upgrade? [y/N] '
  read -r answer
  case "$answer" in
    y|Y|yes|YES) ;;
    *) info "cancelled"; exit 1 ;;
  esac
fi

info "backing up to $BACKUP_DIR"
mkdir -p "$BACKUP_DIR"
chmod 700 "$BACKUP_DIR" 2>/dev/null || true
printf '%s\n' "$PREV" > "$BACKUP_DIR/commit.txt"
[ -f .env ] && cp -p .env "$BACKUP_DIR/.env"
for f in docker-compose.yml docker-compose.minimal.yml .env.example; do
  [ -f "$f" ] && cp -p "$f" "$BACKUP_DIR/$f"
done

# Per-process data files, if they are configured with an absolute or relative path.
for key in INDEX_PATH VECTOR_PATH; do
  if [ -f .env ]; then
    value="$(grep "^${key}=" .env | tail -1 | cut -d= -f2- | tr -d '\r' || true)"
    if [ -n "${value:-}" ] && [ -f "$value" ]; then
      cp -p "$value" "$BACKUP_DIR/$(basename "$value")"
      info "backed up $key -> $BACKUP_DIR/$(basename "$value")"
    fi
  fi
done

# Redis holds API keys, usage, the research queue and snapshots. SAVE + copy is
# enough for a single-node deployment; a managed Redis should use its own backup.
if [ -n "$("${DC[@]}" ps -q redis 2>/dev/null || true)" ]; then
  if "${DC[@]}" exec -T redis redis-cli SAVE >/dev/null 2>&1; then
    cid="$("${DC[@]}" ps -q redis)"
    if docker cp "$cid:/data/dump.rdb" "$BACKUP_DIR/redis-dump.rdb" >/dev/null 2>&1; then
      info "backed up Redis -> $BACKUP_DIR/redis-dump.rdb"
    else
      warn "could not copy Redis dump; back up the Redis volume manually"
    fi
  else
    warn "Redis SAVE failed; back up the Redis volume manually"
  fi
fi

if [ "$BACKUP_ONLY" = 1 ]; then
  info "backup complete; no changes made (--backup-only)"
  exit 0
fi

if [ "$SKIP_PULL" != 1 ]; then
  info "pulling $BRANCH (fast-forward only)"
  git pull --ff-only || die "git pull failed; resolve it, then re-run with --skip-pull if the checkout is already current"
fi

NEW_SHORT="$(git rev-parse --short HEAD)"
info "checkout is now $NEW_SHORT"

info "building images"
"${DC[@]}" build || die "compose build failed; previous containers were not replaced"

info "recreating services"
"${DC[@]}" up -d || die "compose up failed; inspect logs and use the rollback command below"

if [ "$NO_HEALTH" != 1 ]; then
  port="8080"
  if [ -f .env ] && grep -q '^PUBLISH_PORT=' .env; then
    port="$(grep '^PUBLISH_PORT=' .env | tail -1 | cut -d= -f2- | tr -d '\r')"
  fi
  base="http://127.0.0.1:${port:-8080}"
  info "probing $base/livez"
  ok=0
  for _ in $(seq 1 30); do
    if curl -fsS --max-time 3 "$base/livez" >/dev/null 2>&1; then ok=1; break; fi
    sleep 2
  done
  if [ "$ok" != 1 ]; then
    warn "liveness probe did not pass within 60s"
    warn "rollback: git reset --hard $PREV && ${DC[*]} up -d --build"
    exit 1
  fi
  info "liveness ok"
  if curl -fsS --max-time 5 "$base/health" >/tmp/tavilyd-upgrade-health.$$ 2>/dev/null; then
    version="$(grep -o '"version":"[^"]*"' /tmp/tavilyd-upgrade-health.$$ | head -1 | cut -d: -f2- | tr -d '"')"
    info "health ok${version:+ (version $version)}"
    rm -f /tmp/tavilyd-upgrade-health.$$
  else
    warn "/health is degraded or unavailable; inspect: curl -s $base/health"
  fi
fi

cat <<EOF

Upgrade complete.
  previous commit: $PREV_SHORT
  current commit:  $NEW_SHORT
  backup:          $BACKUP_DIR

Rollback:
  git reset --hard $PREV
  ${DC[*]} up -d --build

EOF
