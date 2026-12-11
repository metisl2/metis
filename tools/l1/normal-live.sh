#!/usr/bin/env bash
set -euo pipefail

history=$(mktemp -d "$PWD/build/l1/normal-history.XXXXXX")
METIS_L1_SOURCES="$PWD/build/l1/sources.json" \
METIS_GENESIS_SOURCE_DIR="$PWD/build/l1/source" \
METIS_HISTORY_EXPORT="$history" \
go test -v -count=1 -run '^TestIndependentHistory$' ./node
cp build/l1/source/manifest.json build/l1/source/authority.json build/l1/source/evidence.json build/l1/source/commitments.json build/l1/source/execution.l2state "$history/"
for runtime in "build/l1/source"/0x*.bin; do
  if [[ -f "$runtime" ]]; then cp "$runtime" "$history/"; fi
done
go run ./cmd/metis-node replay signed --network "$history" --records "$history" --datadir "$history/replay" --through "$(jq -er .H "$history/head.json")" --expected-head "$history/head.json"
echo "HISTORY_DIR=$history"
