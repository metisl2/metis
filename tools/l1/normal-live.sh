#!/usr/bin/env bash
set -euo pipefail

work=$(cd "${METIS_L1_DATA:-build/l1}" && pwd)
history=$(mktemp -d "$work/normal-history.XXXXXX")
METIS_L1_SOURCES="$work/sources.json" \
METIS_GENESIS_SOURCE_DIR="$work/source" \
METIS_HISTORY_EXPORT="$history" \
go test -v -count=1 -run '^TestIndependentHistory$' ./node
cp "$work"/source/manifest.json "$work"/source/authority.json "$work"/source/evidence.json "$work"/source/commitments.json "$work"/source/execution.l2state "$history/"
go run ./cmd/metis-node replay signed --network "$history" --records "$history" --datadir "$history/replay" --through "$(jq -er .H "$history/head.json")" --expected-head "$history/head.json"
echo "HISTORY_DIR=$history"
