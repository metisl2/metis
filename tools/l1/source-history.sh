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
bash tools/nextest.sh --check
go build -o "$work/metis-l1-fixture" ./tools/devnet/l1-history
l1_history=("$work/metis-l1-fixture" --network "$l1/source" --l1-references "$l1/sources.json" --seed-source-anchor)

# The finalized endpoint can change between samples. Select a pair only once
# two distinct signed observations authenticate the same finalized block.
first=""
while :; do
  sample=$(mktemp -d "$work/observation.XXXXXX")
  "${l1_history[@]}" --l1-history-dir "$sample" --count 1 --output "$sample/export" > "$sample/anchor.json"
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
# A snapshot at H2 has no cached candidate. The two CL-only results leave
# the parent unchanged, so each retry can use the same native proof.
cp "$out/2.history.json" "$out/3.history.json"
cp "$out/2.history.json" "$out/4.history.json"
cp "$l1/source"/{manifest.json,authority.json,evidence.json,commitments.json,execution.l2state} "$out/"
bn=$(jq -er .bn1 "$l1/sources.json")
slot=$(jq -er .Evidence.light.data.finalized_header.beacon.slot "$out/2.history.json")
curl -fsS "$bn/eth/v2/beacon/blocks/$slot" |
  jq -e '.data.message.body.signed_execution_payload_bid.message | {slot,block_hash,parent_block_hash}' > "$out/bid.json"
METIS_REPLAY_HISTORY_DIR="$out" node tools/run-go-tests.mjs ./l1source TestGloasCapture
go run ./cmd/metis-node genesis inspect records --network "$out" > "$out/genesis_state.json"
METIS_SOURCE_HISTORY="$out/1.history.json" METIS_ALTERNATE_HISTORY="$out/1.alternate.history.json" \
  METIS_MIXED_HISTORY="$out" METIS_GENESIS_SOURCE_DIR="$out" METIS_L1_SOURCES="$l1/sources.json" \
  node tools/run-go-tests.mjs ./node TestMixedHistory
go run ./cmd/metis-node replay signed --network "$out" --records "$out" --datadir "$work/replay" --through 5 --expected-head "$out/head.json"
METIS_REPLAY_HISTORY_DIR="$out" \
  bash tools/nextest.sh run --locked -p metis-protocol --test consensus --no-tests=fail -- --exact publication_history
# Publish only after both replays pass. rename fails if a populated directory
# appeared at the requested name while the capture was running.
node -e 'require("node:fs").renameSync(process.argv[1], process.argv[2])' "$out" "$destination"
echo "Verified source history in $destination"
