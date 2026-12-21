#!/usr/bin/env bash
# Build two continuous ranges, withhold Blob 0 of a nine-position batch,
# stop both publisher and artifact server, and recover on a second CL/EL pair.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p build
work=$(mktemp -d build/replay-da.XXXXXX)
export COMPOSE_PROJECT_NAME="metis-da-$(basename "$work" | tr '[:upper:].' '[:lower:]-')"
server=
observer=
cleanup(){
  if [[ -n "$observer" ]]; then kill "$observer" 2>/dev/null || true; wait "$observer" || true; fi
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
go run ./cmd/metis-node replay signed --network "$work/source" --datadir "$work/producer" --records "$work/history" --through 5 > "$work/head.json"
source tools/da/archive-fixture.sh "$work"
export METIS_DA_BIN="$PWD/$work/metis-da"
go build -o "$METIS_DA_BIN" ./cmd/metis-da
prepare=("$METIS_DA_BIN" builder build --route "$work/route.json" --archive "$work/archive" --network "$work/source" --datadir "$work/producer")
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
"$METIS_DA_BIN" archive serve --archive "$work/archive" --listen 127.0.0.1:0 > "$work/listen" &
server=$!
until [[ -s "$work/listen" ]]; do kill -0 "$server"; sleep 0.1; done
api="http://$(cat "$work/listen")"
source tools/da/publisher.sh
# The verifier gets neither the Publisher database nor its archive configuration.
reader="$PWD/$work/observer"
mkdir "$reader"
cp -R "$work"/{source,history,sources.json,route.json} "$reader/"
go test -c -o "$reader/observer.test" ./internal/noderun
start_reader(){
  rm -f "$reader/stop" "$reader/ready.json"
  (cd internal/noderun && exec env -u AWS_ACCESS_KEY_ID -u AWS_SECRET_ACCESS_KEY -u METIS_DA_ARCHIVE_CONFIG \
    METIS_DA_OBSERVER="$reader" METIS_DA_RESTART="${1:-}" "$reader/observer.test" -test.timeout=45m -test.run '^TestDAFinalizedObserver$' -test.v) &
  observer=$!
  until [[ -s "$reader/ready.json" ]]; do kill -0 "$observer"; sleep 0.2; done
}
stop_reader(){
  touch "$reader/stop"
  wait "$observer"
  observer=
}
start_reader
node tools/da/check-finalized.mjs "$work" 1
first=$(jq -er .ID "$work/first.json")
first_tx=$(publish_group publisher "$first" 0 "$api" | single_carrier)
[[ $(publish_group publisher "$first" 0 "$api" | single_carrier) == "$first_tx" ]]
node tools/da/check-finalized.mjs "$work" 2
"${archive_request[@]}" -X PUT "$archive_endpoint/replay-mirror" >/dev/null
jq '. + [.[0] | .Bucket="replay-mirror"]' "$METIS_DA_ARCHIVE_CONFIG" > "$work/replicas.json"
METIS_DA_ARCHIVE_CONFIG="$work/replicas.json" bash tools/da/reorg-check.sh "$work" "$first" "$api"
middle=$(jq -ers 'select(length==2 and (.[0].BlobVersionedHashes|length)==9) | .[0].ID' "$work/tail.jsonl")
tail=$(jq -ers '.[1].ID' "$work/tail.jsonl")
partial=$(publish_group relay "$middle" 1 "$api" | single_carrier)
echo "$partial" > "$work/partial.tx"
publish_group publisher "$middle" 1 "$api" > "$work/partial.json"
jq -e '.groupIndex==1 and .offset==6 and .count==3 and .covered==3' "$work/partial.json" >/dev/null
node tools/da/check-finalized.mjs "$work" 3
tail_count=$(jq -ers '.[1].BlobVersionedHashes | length' "$work/tail.jsonl")
if (( tail_count > 6 )); then
  publish_group relay "$tail" 1 "$api" | single_carrier > "$work/tail-relay.tx"
fi
publish_group publisher "$tail" all "$api" > "$work/$tail.publication.json"
node tools/da/check-finalized.mjs "$work" 4
publish_group publisher "$middle" 0 "$api" | single_carrier > "$work/completion.tx"
el=$(jq -er .el0 "$work/sources.json")
sender=$(jq -er .Domain.Sender "$work/publisher.account.json")
nonce=$(cast nonce "$sender" --block pending --rpc-url "$el")
# A covered request must succeed even without access to the signing key.
balance=$(cast balance "$sender" --rpc-url "$el")
jq '.KeystoreFile += ".unavailable"' "$work/publisher.publish.json" > "$work/observe-only.json"
"$METIS_DA_BIN" publisher publish "$middle" --all --config "$work/observe-only.json" \
  --permission "$work/publication-permit.json" > "$work/$middle.publication.json"
jq -e '.covered==9 and (.carriers|map(.count))==[6,3] and (.carriers[1].local|not)' "$work/$middle.publication.json" >/dev/null
test "$(cast nonce "$sender" --block pending --rpc-url "$el")" = "$nonce"
test "$(cast balance "$sender" --rpc-url "$el")" = "$balance"
node tools/da/check-finalized.mjs "$work" 5
stop_reader
kill "$server"; wait "$server" || true; server=
"${archive_compose[@]}" stop da-archive
start_reader offline
node tools/da/check-finalized.mjs "$work" 6
stop_reader
jq -se 'map(.stage)==[1,2,3,4,5,6]' "$work"/da-stage-{1..6}.json >/dev/null
echo 'DA finalized stages 1-6 passed'
"${archive_compose[@]}" start da-archive
# Docker may assign a different host port when the archive restarts.
unset METIS_DA_ARCHIVE_CONFIG
source tools/da/archive-fixture.sh "$work"
last=$(bash tools/da/follow-check.sh "$work")
node tools/da/verify-live.mjs "$work" "$partial" "$last"
