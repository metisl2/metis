#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
work=${1:-build/l1}
mkdir -p "$work"
stage=$(mktemp -d "$work/capture.XXXXXX")
trap 'rm -rf "$stage"' EXIT
if [[ -d "$work/source" ]]; then
  cp "$work/source/"{manifest,authority,evidence}.json "$stage/"
  go run ./cmd/metis-node genesis build --network "$work/source" > "$stage/cached.json"
  go run ./cmd/metis-node genesis generate --network "$stage" > "$stage/candidate.json"
  jq -e --slurpfile expected "$work/source/commitments.json" --slurpfile cached "$stage/cached.json" \
    '$expected == [.] and $cached == [.]' "$stage/candidate.json" >/dev/null ||
    { echo "Cached Genesis source does not match the current build inputs." >&2; exit 1; }
  echo "Verified previously captured Genesis source in $work/source"
  exit 0
fi
go run ./tools/devnet/command manifest --network "$work/l2-genesis"
cp "$work/l2-genesis/manifest.json" "$stage/"
sources="$work/sources.json"
bn0=$(jq -er .bn0 "$sources")
bn1=$(jq -er .bn1 "$sources")
el0=$(jq -er .el0 "$sources")
el1=$(jq -er .el1 "$sources")
get() { curl -fsS --max-time 10 "$1"; }
get "$bn1/eth/v1/config/spec" > "$stage/spec.json"
get "$bn1/eth/v1/beacon/genesis" > "$stage/beacon.json"
genesis=$(curl -fsS --max-time 10 -H 'Content-Type: application/json' -d \
  '{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x0",false]}' "$el1" | jq -er .result.hash)
echo "Waiting for both L1 nodes to finalize an executed checkpoint with a light-client bootstrap..."
deadline=$((SECONDS + 720))
while ((SECONDS < deadline)); do
  if checkpoint=$(get "$bn1/eth/v1/beacon/headers/finalized" | jq -er \
    'select(.finalized and .execution_optimistic == false and .data.canonical and (.data.header.message.slot | tonumber) > 0) | .data.root') &&
     get "$bn0/eth/v1/beacon/light_client/bootstrap/$checkpoint" > /dev/null 2>&1 &&
     get "$bn0/eth/v1/beacon/light_client/finality_update" > /dev/null 2>&1; then
    jq -n --arg checkpoint "$checkpoint" --arg genesis "$genesis" --slurpfile beacon "$stage/beacon.json" \
      --slurpfile config "$stage/spec.json" --slurpfile el "$work/network/execution/genesis.json" \
      '$config[0].data as $s | {chain:$el[0].config, genesis:$genesis, beaconGenesis:$beacon[0].data,
        preset:$s.PRESET_BASE, slotSeconds:($s.SECONDS_PER_SLOT|tonumber), fuluEpoch:$s.FULU_FORK_EPOCH, gloasEpoch:$s.GLOAS_FORK_EPOCH,
        lightClient:{Checkpoint:$checkpoint,ForkVersion:$s.FULU_FORK_VERSION}} | if $s.GLOAS_FORK_EPOCH != "18446744073709551615" then .lightClient.GloasVersion=$s.GLOAS_FORK_VERSION else . end' > "$stage/authority.json"
    if node tools/genesis/capture.mjs "$stage/authority.json" "$bn0" "$el0" "$bn1" "$el1" "$stage/evidence.json"; then
      go run ./cmd/metis-node genesis generate --network "$stage" > "$stage/commitments.json"
      rm "$stage/spec.json" "$stage/beacon.json"
      mv "$stage" "$work/source"
      exit 0
    fi
  fi
  sleep 4
done
echo "No verified checkpoint available. Inspect docker compose -f tools/l1/compose.yaml logs." >&2
exit 1
