#!/usr/bin/env bash
# Release build of Ropewalk for Windows. Runs on the devbox (owner rule: every app build happens there).
# Usage: ./build.sh 1.0.0   -> dist/ropewalk-1.0.0-windows-x64.exe (+ arm64) and SHA256SUMS
set -euo pipefail
cd "$(dirname "$0")"
VER="${1:?version, e.g. 1.0.0}"
go test ./... -count=1
mkdir -p dist
for arch in amd64 arm64; do
  name="ropewalk-${VER}-windows-$([ $arch = amd64 ] && echo x64 || echo arm64).exe"
  CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=${VER}" -o "dist/$name" .
done
(cd dist && sha256sum ropewalk-${VER}-*.exe > SHA256SUMS-${VER} && cat SHA256SUMS-${VER})
