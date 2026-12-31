#!/usr/bin/env bash
set -euo pipefail

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
GOOS=linux GOARCH=$(docker version --format '{{.Server.Arch}}') CGO_ENABLED=0 go test -c ./executor/indexer -o "$dir/index.test"
node tools/run-go-tests.mjs TestPressureRecovery -- \
  docker run --rm --read-only --network none --tmpfs /pressure:size=32m -e METIS_INDEX_PRESSURE=1 \
  -v "$dir/index.test:/index.test:ro" -v "$PWD/spec:/spec:ro" -w /executor/indexer \
  --entrypoint /index.test alpine:3.24.4 -test.timeout 60s
