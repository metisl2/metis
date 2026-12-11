#!/usr/bin/env bash
# Build overlapping H1-H3 from an independently running Archive and publish it.
set -euo pipefail
work=$1
source tools/da/archive-fixture.sh "$work"
run=$(mktemp -d "$work/follow.XXXXXX")
go build -o "$run/metis-node" ./cmd/metis-node
source tools/devnet/standalone.sh
status=$(prepare_standalone_node "$run/metis-node" "$run/node" "$work/source" archive)
peer=$(jq -er .PeerID <<< "$status")
admin=$(jq -er .AdminPort "$run/node/network.json")
go run ./cmd/metis-node replay signed --datadir "$run/node" --network "$work/source" --records "$work/history" --resume --through 3 > "$run/head"
"$run/metis-node" run --datadir "$run/node" > "$run/node.log" 2>&1 &
node_pid=$!
builder=
cleanup(){
  if [[ -n "$builder" ]]; then kill "$builder" 2>/dev/null || true; wait "$builder" || true; fi
  kill "$node_pid" 2>/dev/null || true; wait "$node_pid" || true
}
trap cleanup EXIT
origin="http://127.0.0.1:$admin/node/$peer"
until curl -fs "$origin/ready" >/dev/null; do kill -0 "$node_pid"; sleep 0.1; done
"$METIS_DA_BIN" builder run --node "$origin" --route "$work/route.json" --network "$work/source" --archive "$run/tasks" --duration 1s --listen 127.0.0.1:0 > "$run/listen" &
builder=$!
until [[ -s "$run/listen" ]]; do kill -0 "$builder"; sleep 0.1; done
api="http://$(cat "$run/listen")"
deadline=$((SECONDS+60))
until id=$(curl -fs "$api/batches" | jq -er '.IDs[0]'); do
  kill -0 "$builder"; ((SECONDS < deadline)); sleep 0.2
done
curl -fs "$api/batches/$id" > "$run/online.json"
jq -e --slurpfile head "$run/head" '.Manifest.startHeight==1 and .Manifest.endHeight==3 and .Manifest.lastBlockId==$head[0].BlockID' "$run/online.json" >/dev/null
"$METIS_DA_BIN" builder build --archive "$run/offline" --datadir "$work/producer" --network "$work/source" \
  --route "$work/route.json" --through 3 --duration 1s > "$run/offline.json"
jq -se --slurpfile online "$run/online.json" '
  length == 1 and (.[0] | {ID, Manifest, BlobVersionedHashes}) == ($online[0] | {ID, Manifest, BlobVersionedHashes})
' "$run/offline.json" >/dev/null
"$METIS_DA_BIN" publisher publish "$id" --archive-config "$METIS_DA_ARCHIVE_CONFIG" --prepared "$api" --el "$(jq -r .el0 "$work/sources.json")" --route "$work/route.json" --network "$work/source" --journal "$work/journal" --key-file "$work/relay.key"
