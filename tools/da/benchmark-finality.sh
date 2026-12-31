#!/usr/bin/env bash
# Count calls at the pinned geth Pebble boundary without modifying the module cache.
set -euo pipefail
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp go.mod "$work/measure.mod"
cp go.sum "$work/measure.sum"
geth=$(go list -mod=readonly -f '{{.Module.Dir}}' github.com/ethereum/go-ethereum/ethdb/pebble)
cp -R "$geth" "$work/geth"
chmod -R u+w "$work/geth"
go mod edit -modfile="$work/measure.mod" -replace=github.com/ethereum/go-ethereum="$work/geth"
node tools/da/instrument-finality.mjs "$work"
node tools/run-go-tests.mjs ./node -modfile="$work/measure.mod" -mod=readonly -overlay="$work/overlay.json" \
  TestFinalityProjectionCost --require-subtest=growing_history
