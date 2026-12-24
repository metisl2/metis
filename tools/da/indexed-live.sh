#!/usr/bin/env bash
# Isolated Gloas development chain, one local S3 target and a controlled verifier.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p build
work=$(mktemp -d build/indexed.XXXXXX)
echo "$work"
export COMPOSE_PROJECT_NAME="metis-$(basename "$work" | tr '[:upper:].' '[:lower:]-')"
export METIS_L1_SOURCES="$PWD/$work/sources.json"
bin="$PWD/$work/metis-da"
go build -o "$bin" ./cmd/metis-da
go test -c -o "$work/producer.test" ./internal/noderun
cargo build --locked -p metis-da-blob --bin verify-da
cleanup(){
  for pid in ${pub:-} ${builder:-}; do kill "$pid" 2>/dev/null || true; wait "$pid" || true; done
  touch "$work/stop"
  if [[ -n ${producer:-} ]]; then wait "$producer" || true; fi
  docker compose -p "$COMPOSE_PROJECT_NAME" -f tools/l1/compose.yaml --profile da down --volumes
}
trap cleanup EXIT
generator=${ETHGEN:-.local/bin/ethgen}
if [[ ! -x "$generator" ]]; then
  mkdir -p .local/bin
  GOBIN="$PWD/.local/bin" go install github.com/islishude/eth-genesis-generator/cmd/ethgen@v0.0.3
fi
"$generator" init --preset-base "${L1_PRESET:-minimal}" --out "$work" --chain-id 754157 --validator-count 64 --fork gloas \
  --execution-contracts system,utils --consensus-param SLOT_DURATION_MS=2000 \
  --prefund 0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266=100000000000000000000
"$generator" generate --config "$work/genesis.yaml" --out "$work/network"
(umask 077; openssl rand -hex 32 > "$work/jwt")
# Historical Safe views require state even before geth flushes its path history.
METIS_REFERENCE_STATE_SCHEME=hash METIS_REFERENCE_GCMODE=archive METIS_L1_DATA="$work" bash tools/l1/up.sh
bash tools/l1/capture.sh "$work"
node tools/da/deploy-local.mjs "$work"
mkdir "$work/history"
METIS_INDEXED_HISTORY=1 METIS_GENESIS_SOURCE_DIR="$PWD/$work/source" METIS_MIXED_HISTORY="$PWD/$work/history" go test -count=1 -run '^TestMixedHistory$' ./node
unset METIS_DA_ARCHIVE_CONFIG
source tools/da/archive-fixture.sh "$work"
cfg="$work/indexed.json"
permit="$work/indexed-permit.json"
jq --arg store "$METIS_DA_ARCHIVE_CONFIG" '.Indexed=true | .ArchiveConfig=$store | del(.TaskDirectory)' "$work/publisher.account.json" > "$cfg"
(cd internal/noderun && exec env METIS_INDEXED_PRODUCER="$OLDPWD/$work" "$OLDPWD/$work/producer.test" -test.timeout=30m -test.run '^TestIndexedProducer$' -test.v) &
producer=$!
deadline=$((SECONDS+360))
until [[ -s "$work/admin" ]] && node tools/da/derive.mjs "$work/route.json" "$work/source" --anchor >/dev/null 2>&1; do
  kill -0 "$producer"; ((SECONDS<deadline)); sleep 2
done
node=$(cat "$work/admin")
jq -n --arg url "$node" --arg path "$work/archive" --arg config "$cfg" --arg permission "$permit" \
 '{Node:$url,Archive:$path,Listen:"127.0.0.1:0",Duration:"2s",MinFreeBytes:1073741824,MaxPendingBatches:1,Publisher:{Config:$config,Permission:$permission}}' > "$work/da.json"
"$bin" tx init --config "$cfg"
combined(){
  : > "$work/listen"
  "$bin" run --config "$work/da.json" > "$work/listen" &
  builder=$!
  listen
}
listen(){
  until [[ -s "$work/listen" ]]; do kill -0 "$builder"; sleep .2; done
  api="http://$(head -1 "$work/listen")"
}
advance(){
  echo "$1" > "$work/through"
  deadline=$((SECONDS+180))
  until curl -fsS "$api/batches" | jq -e --argjson count "$1" '(.IDs|length)==$count' >/dev/null; do
    kill -0 "$producer" "$builder"; ((SECONDS<deadline)); sleep 1
  done
  id=$(curl -fsS "$api/batches"|jq -er '.IDs[-1]')
  curl -fsS "$api/batches/$id" > "$work/$1.batch.json"
  jq -e --argjson h "$1" '.Manifest.startHeight==$h and .Manifest.endHeight==$h' "$work/$1.batch.json" >/dev/null
}
included(){
  deadline=$((SECONDS+300))
  until jq -e --argjson h "$1" '.task.Progress | .Known and .Accepted.H==0 and .Published.H==$h' "$work/publisher.status.json" >/dev/null 2>&1; do
    kill -0 "${pub:-$builder}"; ((SECONDS<deadline)) || { cat "$work/publisher.status.json"; exit 1; }; sleep 1
  done
  cp "$work/publisher.status.json" "$work/$1.status.json"
}
stop_builder(){ kill "$builder"; wait "$builder"; builder=; }
publisher(){
  "$bin" publisher run --config "$cfg" --permission "$permit" &
  pub=$!
}
stop_publisher(){ kill "$pub"; wait "$pub"; pub=; }
combined
advance 1
until curl -fsS "$api/builder/status" | jq -e '.BacklogPaused and .Pending==1 and .Ready==false and .State=="Ready" and .API=="Running" and .Publisher=="Running" ' > /dev/null; do
  ((SECONDS<deadline)); sleep 1
done
touch "$work/offline"
until curl -fsS "$api/builder/status" | jq -e '.State=="Unavailable"' >/dev/null; do
  ((SECONDS<deadline)); sleep 1
done
curl -fsS "$api/builder/status" > "$work/offline.json"
curl -fsS "$api/batches/$id" | cmp - "$work/1.batch.json"
cp "$work/publisher.status.json" "$work/withheld.json"
jq -e '.canSend==false' "$work/withheld.json"
jq '.Indexed=true' "$work/publication-permit.json" > "$permit"
# Require a reconciliation that started after the permission was installed.
# A whole-second boundary avoids comparing fractional RFC3339 strings.
installed=$(date -u +%s)
until jq -e --argjson installed "$installed" '
  (.lastReconcile | sub("\\.[0-9]+Z$";"Z") | fromdateiso8601) > $installed and
  .lastError=="prepared_unavailable" and .canSend==false and
  .task.Progress.Known==false and .pendingNonces==0 and .nextNonce==0' "$work/publisher.status.json" >/dev/null; do
  ((SECONDS<deadline)); sleep 1
done
cp "$work/publisher.status.json" "$work/paused.json"
rm "$work/offline"
included 1
curl -fsS "$api/builder/status" | jq -e '.Ready and .Pending==0 and (.BacklogPaused|not)' > /dev/null
advance 2
included 2
stop_builder
combined
advance 3
included 3
jq -e '(.BlobVersionedHashes|length)>6' "$work/3.batch.json"
stop_builder
: > "$work/listen"
"$bin" builder run --node "$node" --network "$work/source" --route "$work/route.json" --archive "$work/archive" --listen 127.0.0.1:0 --duration 2s > "$work/listen" &
builder=$!
listen
advance 4
jq --arg api "$api" '.Prepared=$api' "$cfg" > "$cfg.tmp"
mv "$cfg.tmp" "$cfg"
publisher
included 4
stop_publisher
publisher
advance 5
included 5
stop_publisher
stop_builder
touch "$work/stop"
wait "$producer"
producer=
bash tools/da/indexed-verify.sh "$work"
