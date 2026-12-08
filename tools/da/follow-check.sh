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
go run ./cmd/metis-replay files --datadir "$run/node" --network "$work/source" --history "$work/history" --resume --count 3 > "$run/head"
"$run/metis-node" run --dir "$run/node" > "$run/node.log" 2>&1 &
node_pid=$!
builder=
cleanup(){
  if [[ -n "$builder" ]]; then kill "$builder" 2>/dev/null || true; wait "$builder" || true; fi
  kill "$node_pid" 2>/dev/null || true; wait "$node_pid" || true
}
trap cleanup EXIT
origin="http://127.0.0.1:$admin/node/$peer"
until curl -fs "$origin/ready" >/dev/null; do kill -0 "$node_pid"; sleep 0.1; done
"$METIS_SUBMITTER_BIN" follow --node "$origin" --route "$work/route.json" --network "$work/source" --archive "$run/tasks" --duration 1s --listen 127.0.0.1:0 > "$run/listen" &
builder=$!
until [[ -s "$run/listen" ]]; do kill -0 "$builder"; sleep 0.1; done
api="http://$(cat "$run/listen")"
deadline=$((SECONDS+60))
until id=$(curl -fs "$api/batches" | jq -er '.IDs[0]'); do
  kill -0 "$builder"; ((SECONDS < deadline)); sleep 0.2
done
curl -fs "$api/batches/$id" | jq -e --slurpfile head "$run/head" '.Manifest.startHeight==1 and .Manifest.endHeight==3 and .Manifest.lastBlockId==$head[0].BlockID' >/dev/null
"$METIS_SUBMITTER_BIN" publish "$id" --archive-config "$METIS_DA_ARCHIVE_CONFIG" --prepared "$api" --el "$(jq -r .el0 "$work/sources.json")" --route "$work/route.json" --network "$work/source" --journal "$work/journal" --key "$work/relay.key"
