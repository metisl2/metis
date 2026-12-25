#!/usr/bin/env bash
set -euo pipefail
work=$1
run=$(mktemp -d "$work/bridge-snapshot.XXXXXX")
go build -o "$run/metis-node" ./cmd/metis-node
source tools/devnet/standalone.sh
prepare_standalone_node "$run/metis-node" "$run/archive" "$work/source" archive >/dev/null
replay=(go run ./cmd/metis-node replay signed --network "$work/source" --records "$work/history")
final=$(jq -er .H "$work/head.json")
"${replay[@]}" --datadir "$run/archive" --resume --through "$final" --expected-head "$work/head.json" >/dev/null
anchor=${2:-enabled}
if [[ $anchor == asset-minted ]]; then
  METIS_SOLVENCY_ARCHIVE="$PWD/$run/archive" go test -count=1 -v ./rpc -run '^TestArchivedBridgeSolvency$' | tee "$run/solvency.log"
  grep -q '^--- PASS: TestArchivedBridgeSolvency (' "$run/solvency.log"
fi
accepted=$(jq -er .acceptedID "$work/$anchor.accepted.json")
cpid=$(jq -er .id "$work/window/settlement-next.json")
evidence="$work/accepted-finality"
# Re-authenticate the earlier record under the Gloas registry checkpoint.
node tools/da/accepted-evidence.mjs "$work" next "$anchor"
version=$(jq -er .HistoryVersion "$evidence/$cpid.registration.json")
trust=(--route "$work/route.json" --history-version "$version" --checkpoint-id "$cpid" --accepted-id "$accepted")
full=(--history.mode full --network "$work/source" --listen /ip4/127.0.0.1/udp/0/quic-v1)
"$run/metis-node" snapshot --datadir "$run/archive" export "${trust[@]}" --registration "$evidence/$cpid.registration.json" --accepted-evidence "$evidence/$accepted.$cpid.evidence.json" "$run/bridge.json"
jq '.OutboxRequests=[]' "$run/bridge.json" > "$run/missing-opening.json"
if "$run/metis-node" snapshot --datadir "$run/full" import "${trust[@]}" "${full[@]}" "$run/missing-opening.json" 2>"$run/rejection.txt"; then
  echo "Snapshot import accepted a missing Outbox opening" >&2
  exit 1
fi
rg -q 'snapshot execution requests mismatch' "$run/rejection.txt"
"$run/metis-node" snapshot --datadir "$run/full" import "${trust[@]}" "${full[@]}" "$run/bridge.json"
if [[ $anchor == enabled ]]; then
  METIS_BRIDGE_RUN="$PWD/$work" METIS_INDEX_ARCHIVE="$PWD/$run/archive" METIS_INDEX_SNAPSHOT="$PWD/$run/full" \
    go test -count=1 -v ./executor/indexer -run '^TestInstalledBridgeArchive$'
fi
METIS_BRIDGE_ANCHOR="$anchor" METIS_BRIDGE_RUN="$PWD/$work" METIS_BRIDGE_SNAPSHOT="$PWD/$run/full" go test -count=1 -v ./rpc -run '^TestBridgeSnapshotContinuation$' | tee "$run/continuation.log"
grep -q '^--- PASS: TestBridgeSnapshotContinuation (' "$run/continuation.log"
