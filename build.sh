#!/usr/bin/env bash
# Cross-compile Ferry for every supported platform into dist/.
# Needs only a Go toolchain (1.22+); no cgo, so it works from any OS.
set -euo pipefail
cd "$(dirname "$0")"
GO=${GO:-go}
VERSION=$(sed -n 's/.*appVersion *= *"\(.*\)".*/\1/p' main.go)
mkdir -p dist
build() {
  local os=$1 arch=$2 out=$3
  echo "  $out"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch "$GO" build -trimpath -ldflags "-s -w" -o "dist/$out" .
}
echo "Building Ferry $VERSION"
build windows amd64 ferry-windows-x64.exe
build windows arm64 ferry-windows-arm64.exe
build darwin  arm64 ferry-mac-apple-silicon
build darwin  amd64 ferry-mac-intel
build linux   amd64 ferry-linux-x64
build linux   arm64 ferry-linux-arm64
(cd dist && sha256sum ferry-* > SHA256SUMS)
ls -lh dist
