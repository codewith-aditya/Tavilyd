#!/usr/bin/env bash
#
# Build release archives for every supported platform.
#
#   scripts/release.sh [version] [outdir]
#
# The version defaults to `git describe` and is stamped into the server binary
# through -X main.buildVersion, which is what /health and the startup log report.
# Everything is built with CGO_ENABLED=0 so the binaries are static and run on
# distroless/scratch images.
#
# Output in <outdir> (default: dist/):
#
#   tavilyd_<version>_<os>_<arch>.tar.gz    (linux, darwin)
#   tavilyd_<version>_<os>_<arch>.zip       (windows)
#   tavilyd_<version>_<os>_<arch>[.exe]     standalone server binary
#   tavilyd-mcp_<version>_<os>_<arch>[.exe]         standalone MCP adapter
#   tavilyd-proxyrelay_<version>_<os>_<arch>[.exe]  standalone relay
#   tavilyd-chatproxy_<version>_<os>_<arch>[.exe]   standalone chat gateway
#   checksums.txt                           sha256 of every file above
#
# Each archive contains the API server (`tavilyd`), the MCP adapter
# (`tavilyd-mcp`), the proxy relay (`tavilyd-proxyrelay`), the chat gateway
# (`tavilyd-chatproxy`), README, LICENSE and .env.example.
set -euo pipefail

cd "$(dirname "$0")/.."

VERSION="${1:-}"
if [ -z "$VERSION" ]; then
  VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
fi
VERSION="${VERSION#v}"

OUT="${2:-dist}"
TARGETS=(
  "linux/amd64"
  "linux/arm64"
  "darwin/amd64"
  "darwin/arm64"
  "windows/amd64"
  "windows/arm64"
)

mkdir -p "$OUT"
rm -f "$OUT"/*.tar.gz "$OUT"/*.zip "$OUT"/checksums.txt
rm -f "$OUT"/tavilyd_"${VERSION}"_* "$OUT"/tavilyd-*

have_zip=1
command -v zip >/dev/null 2>&1 || have_zip=0

stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT

build() { # $1=GOOS $2=GOARCH $3=binary path $4=package
  CGO_ENABLED=0 GOOS="$1" GOARCH="$2" go build \
    -trimpath -buildvcs=false \
    -ldflags "-s -w -X main.buildVersion=${VERSION}" \
    -o "$3" "./$4"
}

for target in "${TARGETS[@]}"; do
  GOOS="${target%%/*}"
  GOARCH="${target##*/}"
  name="tavilyd_${VERSION}_${GOOS}_${GOARCH}"
  dir="${stage}/${name}"
  mkdir -p "$dir"

  # Only the server binary carries main.buildVersion; -X on the others is a no-op.
  build "$GOOS" "$GOARCH" "${dir}/tavilyd" cmd/server
  build "$GOOS" "$GOARCH" "${dir}/tavilyd-mcp" cmd/mcp
  build "$GOOS" "$GOARCH" "${dir}/tavilyd-proxyrelay" cmd/proxyrelay
  build "$GOOS" "$GOARCH" "${dir}/tavilyd-chatproxy" cmd/chatproxy

  suffix=""
  if [ "$GOOS" = "windows" ]; then
    suffix=".exe"
    for f in tavilyd tavilyd-mcp tavilyd-proxyrelay tavilyd-chatproxy; do
      mv "${dir}/${f}" "${dir}/${f}.exe"
    done
  fi
  # Standalone copies next to the archives: downloading one binary should not
  # require unpacking a tarball.
  for f in tavilyd tavilyd-mcp tavilyd-proxyrelay tavilyd-chatproxy; do
    cp "${dir}/${f}${suffix}" "${OUT}/${f}_${VERSION}_${GOOS}_${GOARCH}${suffix}"
  done
  cp README.md LICENSE .env.example "$dir/"

  if [ "$GOOS" = "windows" ]; then
    if [ "$have_zip" = "1" ]; then
      (cd "$stage" && zip -qr "${name}.zip" "${name}")
      mv "${stage}/${name}.zip" "$OUT/"
    else
      echo "note: zip missing, skipping ${name}.zip (CI has zip)" >&2
    fi
  else
    tar -C "$stage" -czf "${OUT}/${name}.tar.gz" "$name"
  fi
  rm -rf "$dir"
  echo "built ${name}"
done

# Checksums over whatever archives were actually produced (a machine without
# `zip` skips the windows ones). Plain file names, no "./" prefix.
shopt -s nullglob
archives=("$OUT"/*.tar.gz "$OUT"/*.zip "$OUT"/tavilyd*_*_*)
shopt -u nullglob
if [ ${#archives[@]} -gt 0 ]; then
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$OUT" && sha256sum "${archives[@]##*/}" | sort -u > checksums.txt)
  elif command -v shasum >/dev/null 2>&1; then
    (cd "$OUT" && shasum -a 256 "${archives[@]##*/}" | sort -u > checksums.txt)
  else
    echo "warning: no sha256 tool found, checksums.txt not written" >&2
  fi
fi

echo
echo "artifacts in ${OUT}/:"
ls -1 "$OUT" | sed 's/^/  /'
