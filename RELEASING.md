# Releasing

Two separate things live in this file: getting the source onto GitHub, and
publishing binaries as a GitHub Release. They have different failure modes, so
they are kept apart.

## 1. Pushing this tree to GitHub

The working copy this bundle was assembled from has its own git history (one
`baseline` commit), which is **unrelated** to the history of
`github.com/codewith-aditya/tavilyd`. Do not `git push --force` it: that would
rewrite the remote branch and drop its history.

Instead, replay the tree onto the real history. The bundle is a strict superset
of the current `release/v1` tree (no remote file is missing from it), so a copy
only adds and modifies:

```bash
cd /tmp
git clone git@github.com:codewith-aditya/tavilyd.git tavilyd-push
cd tavilyd-push
git checkout release/v1

# Remove the working tree but keep .git, then unpack the bundle's tree into it.
# `git archive` uses the bundle's own commit, so no .git directory comes along.
find . -mindepth 1 -maxdepth 1 ! -name .git -exec rm -rf {} +
(cd /path/to/tavilyd-full-bundle/tavilyd && git archive HEAD) | tar -x -C .

git status --short | head          # review what changed
git add -A
git commit -m "feat: idempotent retries, billing periods, cached answers, tracing"
git push origin release/v1
```

Verify afterwards that nothing was deleted:

```bash
git diff --stat origin/release/v1~1 origin/release/v1 | tail -3
git log --oneline -3
```

CI (`.github/workflows/ci.yml`) runs on `main`, `release/v1` and tags, so the
push should go green before you tag — the release workflow refuses to publish a
tree that fails `go vet` or `go test`.

## 2. Publishing binaries

Tagging is the whole trigger:

```bash
git tag -a v1.1.1 -m "tavilyd v1.1.1"
git push origin v1.1.1
```

`.github/workflows/release.yml` then:

1. runs `go vet ./...` and `go test -count=1 ./...` (a red tree is not published);
2. calls `scripts/release.sh "$TAG" dist`, which cross-compiles with
   `CGO_ENABLED=0` for six targets and writes:

   | artifact | contents |
   |---|---|
   | `tavilyd_<version>_linux_amd64.tar.gz` | `tavilyd`, `tavilyd-mcp`, `tavilyd-proxyrelay`, `tavilyd-chatproxy`, `README.md`, `LICENSE`, `.env.example` |
   | `tavilyd_<version>_linux_arm64.tar.gz` | same |
   | `tavilyd_<version>_darwin_amd64.tar.gz` / `_arm64` | same |
   | `tavilyd_<version>_windows_amd64.zip` / `_arm64` | same, with `.exe` suffixes |
   | `tavilyd[-mcp|-proxyrelay|-chatproxy]_<version>_<os>_<arch>[.exe]` | each tool standalone, so a single binary needs no unpacking |
   | `checksums.txt` | sha256 of every archive **and** every standalone binary |

3. creates the GitHub Release with `gh release create … --generate-notes` and
   attaches every file in `dist/`.

A second job (`images`) then publishes container images to the GitHub Container
Registry for the same tag, for `linux/amd64` and `linux/arm64`:

| image | from | tags |
|---|---|---|
| `ghcr.io/<owner>/tavilyd` | `Dockerfile` | `1.1.1`, `1.1`, `latest` |
| `ghcr.io/<owner>/tavilyd-proxyrelay` | `Dockerfile.relay` | `1.1.1`, `1.1`, `latest` |
| `ghcr.io/<owner>/tavilyd-mcp` | `Dockerfile.mcp` | `1.1.1`, `1.1`, `latest` |
| `ghcr.io/<owner>/tavilyd-chatproxy` | `Dockerfile.chatproxy` | `1.1.1`, `1.1`, `latest` |

`needs: release` means a red test run or a broken archive stops both the Release
and the registry push. OCI labels carry the source repo, version and licence.

The version is stamped into the server binary with
`-ldflags "-X main.buildVersion=<tag>"`, so `/health`, the startup log line and
`tavilyd -version`-style output all report the released tag instead of the
`api.Version` constant.

### Reproducing a release locally

```bash
bash scripts/release.sh v1.1.1 dist
ls -lh dist
(cd dist && sha256sum -c checksums.txt)
```

`zip` is only needed for the windows artifacts; on a machine without it the
script skips them with a note and still produces every tarball plus checksums.
`scripts/release.sh` is plain bash and runs with the same Go toolchain CI uses,
so a local run is a real rehearsal.

### Verifying a download

```bash
TAG=v1.1.1
OS=linux; ARCH=amd64
curl -LO "https://github.com/codewith-aditya/tavilyd/releases/download/$TAG/tavilyd_${TAG#v}_${OS}_${ARCH}.tar.gz"
curl -LO "https://github.com/codewith-aditya/tavilyd/releases/download/$TAG/checksums.txt"
sha256sum -c checksums.txt --ignore-missing
tar -xzf "tavilyd_${TAG#v}_${OS}_${ARCH}.tar.gz"
./tavilyd_${TAG#v}_${OS}_${ARCH}/tavilyd   # prints the version at startup
```

### Using the published images

```bash
VERSION=1.1.1
docker pull ghcr.io/codewith-aditya/tavilyd:$VERSION
docker pull ghcr.io/codewith-aditya/tavilyd-proxyrelay:$VERSION
docker pull ghcr.io/codewith-aditya/tavilyd-mcp:$VERSION

docker run --rm -p 8080:8080 --env-file .env ghcr.io/codewith-aditya/tavilyd:$VERSION

# MCP adapter in streamable-HTTP mode (it talks to the API above)
docker run --rm -p 8090:8090   -e MCP_API_URL=http://host.docker.internal:8080 -e MCP_API_KEY=$API_KEY   ghcr.io/codewith-aditya/tavilyd-mcp:$VERSION
```

The MCP image defaults to `-http :8090`; pass `-` arguments to run it over stdio
instead (`docker run -i ... tavilyd-mcp`). It has no shell and no curl, so there
is no HEALTHCHECK: probe `GET /health` on port 8090 from outside.

Two operational notes:

- **Packages default to private.** After the first publish, open the package page
  (Profile → Packages → tavilyd → Package settings) and set visibility to
  *public* if you want anonymous `docker pull`. Until then, `docker login ghcr.io`
  with a token that has `read:packages` is required.
- **The API image is distroless nonroot** (`gcr.io/distroless/static-debian12`),
  with `/server -healthcheck` as the health probe; there is no shell in the image,
  so debugging inside it needs `docker debug` or a copy of the binary.

### What is not published

- **No GPU reranker wheel.** `reranker-gpu/` is a Python sidecar with its own
  `requirements.txt`; build it from the archive if you need it.
- **No `dist/` in git.** It is ignored; only workflow runs produce artifacts.
- **No multi-arch manifest for the compose stack.** `docker compose` still builds
  from `Dockerfile`; the published images are for running the API out of compose.
