#!/usr/bin/env bash
# Build two continuous ranges, withhold Blob 0 of a nine-position batch,
# stop both publisher and artifact server, and recover on a second CL/EL pair.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p build
work=$(mktemp -d build/replay-da.XXXXXX)
export COMPOSE_PROJECT_NAME="metis-da-$(basename "$work" | tr '[:upper:].' '[:lower:]-')"
server=
cleanup(){
  if [[ -n "$server" ]]; then kill "$server" 2>/dev/null || true; wait "$server" 2>/dev/null || true; fi
  docker compose -p "$COMPOSE_PROJECT_NAME" -f tools/l1/compose.yaml --profile da down --volumes
}
trap cleanup EXIT
generator=${ETHGEN:-.local/bin/ethgen}
if [[ ! -x "$generator" ]]; then
  mkdir -p .local/bin
  GOBIN="$PWD/.local/bin" go install github.com/islishude/eth-genesis-generator/cmd/ethgen@v0.0.3
fi
"$generator" init --preset-base "${L1_PRESET:-minimal}" --out "$work" --chain-id 754157 --validator-count 64 --fork fulu \
  --execution-contracts system,utils --consensus-param SLOT_DURATION_MS=2000 \
  --prefund 0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266=100000000000000000000
"$generator" generate --config "$work/genesis.yaml" --out "$work/network"
(umask 077; openssl rand -hex 32 > "$work/jwt")
# Historical Safe views require state even before geth flushes its path history.
METIS_REFERENCE_STATE_SCHEME=hash METIS_REFERENCE_GCMODE=archive METIS_L1_DATA="$work" bash tools/l1/up.sh
bash tools/l1/capture.sh "$work"
node tools/da/deploy-local.mjs "$work"
mkdir "$work/history"
METIS_L1_SOURCES="$PWD/$work/sources.json" METIS_GENESIS_SOURCE_DIR="$PWD/$work/source" \
  METIS_MIXED_HISTORY="$PWD/$work/history" go test -count=1 -run '^TestMixedHistory$' ./node
go run ./cmd/metis-replay files --network "$work/source" --datadir "$work/producer" --history "$work/history" --count 5 > "$work/head.json"
source tools/da/archive-fixture.sh "$work"
export METIS_SUBMITTER_BIN="$PWD/$work/metis-submitter"
go build -o "$METIS_SUBMITTER_BIN" ./cmd/metis-submitter
prepare=("$METIS_SUBMITTER_BIN" prepare --route "$work/route.json" --archive "$work/archive" --network "$work/source" --datadir "$work/producer")
# Wait for the deployment's authoritative Safe state before reading the Genesis anchor.
deadline=$((SECONDS+360))
until node tools/da/derive.mjs "$work/route.json" "$work/source" --anchor >/dev/null 2>&1; do
  ((SECONDS < deadline)) || { echo "Settlement deployment did not become Safe" >&2; exit 1; }
  sleep 2
done
"${prepare[@]}" --through 2 > "$work/first.json"
# Freeze H3 on its own so this gate exercises a partially published nine-Blob Batch.
"${prepare[@]}" --through 3 --none > "$work/tail.jsonl"
"${prepare[@]}" --through 5 --none >> "$work/tail.jsonl"
"$METIS_SUBMITTER_BIN" serve --archive "$work/archive" --listen 127.0.0.1:0 > "$work/listen" &
server=$!
until [[ -s "$work/listen" ]]; do kill -0 "$server"; sleep 0.1; done
api="http://$(cat "$work/listen")"
pub=("$METIS_SUBMITTER_BIN" publish --archive-config "$METIS_DA_ARCHIVE_CONFIG" --prepared "$api" --el "$(jq -r .el0 "$work/sources.json")" --contract "$(jq -r .address "$work/route.json")" --journal "$work/journal")
first=$(jq -r .ID "$work/first.json")
first_tx=$("${pub[@]}" "$first" --key "$work/publisher.key")
[[ $("${pub[@]}" "$first" --key "$work/publisher.key") == "$first_tx" ]]
bash tools/da/reorg-check.sh "$work" "$first" "$api"
partial=
while IFS= read -r batch; do
  id=$(jq -r .ID <<< "$batch")
  count=$(jq '.Manifest.blobVersionedHashes|length' <<< "$batch")
  for ((i=count-1;i>=0;i--)); do
    key="$work/publisher.key"; if (( i % 2 )); then key="$work/relay.key"; fi
    last=$("${pub[@]}" "$id" --index "$i" --key "$key")
    if [[ -z "$partial" && $i -gt 0 ]]; then partial=$last; fi
  done
done < "$work/tail.jsonl"
kill "$server"; wait "$server" || true; server=
last=$(bash tools/da/follow-check.sh "$work")
node tools/da/verify-live.mjs "$work" "$partial" "$last"
