#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
cd "$SCRIPT_DIR/.."

GOOS="${GOOS:-linux}"
GOARCH="${GOARCH:-amd64}"
OUTPUT="${OUTPUT:-dist/oracle-bench}"

if [ ! -f go.sum ]; then
  go mod tidy
fi

mkdir -p "$(dirname "$OUTPUT")"
if [ "${ORACLE_OCI:-0}" = "1" ]; then
  CGO_ENABLED=1 GOOS="$GOOS" GOARCH="$GOARCH" go build -tags oci -ldflags="-s -w" -o "$OUTPUT" .
else
  CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" go build -ldflags="-s -w" -o "$OUTPUT" .
fi
