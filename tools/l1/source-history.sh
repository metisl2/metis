#!/usr/bin/env bash
# Capture and replay a fresh publication history from two reference pairs.
set -euo pipefail
cd "$(dirname "$0")/../.."
l1=$(cd "${1:-build/l1}" && pwd)
destination=${2:-build/source-history}
mkdir -p "$(dirname "$destination")"
work=$(mktemp -d "$(cd "$(dirname "$destination")" && pwd)/.source-history.XXXXXX")
trap 'rm -rf "$work"' EXIT
out=$work/history
mkdir "$out"
if [[ -e "$destination" ]]; then
  if [[ $# -ge 2 ]]; then
    echo "Capture destination exists: $destination. Choose a new output directory." >&2
    exit 1
  fi
  destination=$destination.${work##*.}
fi
go build -o "$work/metis-l1-fixture" ./tools/devnet/l1-history
l1_history=("$work/metis-l1-fixture" --network "$l1/source" --l1-references "$l1/sources.json" --seed-source-anchor)

if [[ ${3:-} == gloas ]]; then
  # Sample from the first post-fork attestation; the collector verifies its proof.
  bn=$(jq -er .bn0 "$l1/sources.json")
  fork_slot=$(curl -fsS "$bn/eth/v1/config/spec" | jq -er '.data | (.GLOAS_FORK_EPOCH|tonumber)*(.SLOTS_PER_EPOCH|tonumber)')
  deadline=$((SECONDS+720))
  until curl -fsS "$bn/eth/v1/beacon/light_client/finality_update" | jq -e --argjson start "$fork_slot" \
    '.version=="gloas" and (.data.attested_header.beacon.slot|tonumber)>=$start' >/dev/null; do
    ((SECONDS < deadline)) || { echo "Missing Gloas finality update" >&2; exit 1; }
    sleep 1
  done
fi

# The finalized endpoint can change between samples. Select a pair only once
# two distinct signed observations authenticate the same finalized block.
first=""
while :; do
  sample=$(mktemp -d "$work/observation.XXXXXX")
  "${l1_history[@]}" --l1-history-dir "$sample" --count 1 --output "$sample/export" > "$sample/anchor.json"
  if [[ ${3:-} == gloas ]]; then
    if ! jq -e '.Evidence.light.version == "gloas"' "$sample/export/000001.history.json" >/dev/null; then
      rm -rf "$sample"
      sleep 1
      continue
    fi
    if jq -e --argjson start "$fork_slot" '(.Evidence.light.data.finalized_header.beacon.slot|tonumber) < $start' "$sample/export/000001.history.json" >/dev/null; then
      cp "$sample/export/000001.history.json" "$out/transition.history.json"
      rm -rf "$sample"
      sleep 1
      continue
    fi
    [[ -s "$out/transition.history.json" ]] || { echo 'Missed Fulu finalized header in Gloas response' >&2; exit 1; }
  fi
  if [[ -n "$first" ]] && jq -e --slurpfile old "$first/anchor.json" \
    '.Finality == $old[0].Finality and .Observation != $old[0].Observation' "$sample/anchor.json" >/dev/null; then
    cp "$first/export/000001.history.json" "$out/1.history.json"
    cp "$sample/export/000001.history.json" "$out/1.alternate.history.json"
    break
  fi
  if [[ -n "$first" ]]; then rm -rf "$first"; fi
  first=$sample
  sleep 1
done
# Restart the collector and extend the selected history from its archived tip.
"${l1_history[@]}" --l1-history-dir "$first" --count 2 --output "$first/extended"
cp "$first/extended/000002.history.json" "$out/2.history.json"
cp "$l1/source"/{manifest.json,authority.json,evidence.json,commitments.json,execution.l2state} "$out/"
for runtime in "$l1/source"/0x*.bin; do
  if [[ -f "$runtime" ]]; then cp "$runtime" "$out/"; fi
done
if [[ ${3:-} == gloas ]]; then
  bn=$(jq -er .bn1 "$l1/sources.json")
  slot=$(jq -er .Evidence.light.data.finalized_header.beacon.slot "$out/2.history.json")
  curl -fsS "$bn/eth/v2/beacon/blocks/$slot" |
    jq -e '.data.message.body.signed_execution_payload_bid.message | {slot,block_hash,parent_block_hash}' > "$out/bid.json"
  METIS_REPLAY_HISTORY_DIR="$out" go test -count=1 ./l1source -run '^TestGloasCapture$'
fi
go run ./cmd/metis-node genesis inspect records --network "$out" > "$out/genesis_state.json"
METIS_SOURCE_HISTORY="$out/1.history.json" METIS_ALTERNATE_HISTORY="$out/1.alternate.history.json" \
  METIS_MIXED_HISTORY="$out" METIS_GENESIS_SOURCE_DIR="$out" METIS_L1_SOURCES="$l1/sources.json" \
  go test -count=1 ./node -run '^TestMixedHistory$'
go run ./cmd/metis-node replay signed --network "$out" --records "$out" --datadir "$work/replay" --through 5 --expected-head "$out/head.json"
METIS_REPLAY_HISTORY_DIR="$out" cargo test --locked -p metis-protocol --test consensus publication_history
# Publish only after both replays pass. rename fails if a populated directory
# appeared at the requested name while the capture was running.
node -e 'require("node:fs").renameSync(process.argv[1], process.argv[2])' "$out" "$destination"
echo "Verified source history in $destination"
