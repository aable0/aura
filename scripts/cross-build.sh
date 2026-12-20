#!/usr/bin/env bash
# Cross-compile aura on a laptop/desktop for the machine it will run on.
# Defaults to linux/arm64 (Raspberry Pi and similar boards); override with
# the usual Go variables, e.g. `GOARCH=amd64 ./scripts/cross-build.sh`.
# Do NOT run `go build` on a small board — it can lock the machine up.
set -euo pipefail
cd "$(dirname "$0")/.."
export CGO_ENABLED=0
export GOOS="${GOOS:-linux}"
export GOARCH="${GOARCH:-arm64}"
OUT="${1:-./aura-$GOOS-$GOARCH}"
go mod tidy
go build -trimpath -ldflags='-s -w' -o "$OUT" .
echo "built $OUT ($(GOOS= GOARCH= go version))"
ls -lh "$OUT"
echo "copy it to the server as <app dir>/aura, or let scripts/deploy.sh do it"
