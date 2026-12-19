#!/usr/bin/env bash
set -euo pipefail
work=$1
name=$2
through=$3
shift 3
source tools/da/archive-fixture.sh "$work"
export METIS_DA_BIN="$PWD/$work/metis-da"
resume=false
for flag in "$@"; do [[ $flag != --next ]] || resume=true; done
go build -o "$METIS_DA_BIN" ./cmd/metis-da
common=(--archive "$work/archive" --network "$work/source" --datadir "$work/producer")
route=${METIS_DA_ROUTE:-$work/route.json}
server=
cleanup(){ if [[ -n "$server" ]]; then kill "$server"; wait "$server" || true; fi; }
trap cleanup EXIT

if [[ $resume != true || ! -s "$work/$name.batch.json" ]]; then
  "$METIS_DA_BIN" builder build "${common[@]}" --route "$route" --through "$through" "$@" > "$work/$name.batch.tmp"
  mv "$work/$name.batch.tmp" "$work/$name.batch.json"
fi
id=$(jq -ers 'if length == 1 then .[0].ID else error("range preparation requires exactly one sealed batch") end' "$work/$name.batch.json")
: > "$work/$name.listen"
"$METIS_DA_BIN" archive serve --archive "$work/archive" --listen 127.0.0.1:0 > "$work/$name.listen" &
server=$!
until [[ -s "$work/$name.listen" ]]; do kill -0 "$server"; sleep 0.1; done
count=$(jq '.BlobVersionedHashes|length' "$work/$name.batch.json")
source tools/da/publisher.sh
api="http://$(cat "$work/$name.listen")"
# The broadcaster's port can change when the persistent EL pair restarts.
el=$(jq -er .el0 "$work/sources.json")
if [[ ${METIS_CHECK_ARCHIVE_GATE:-0} == 1 && $name == fulu ]]; then
  publisher=$(jq -er .Domain.Sender "$work/publisher.account.json")
  nonce=$(cast nonce "$publisher" --block pending --rpc-url "$el")
  jq '. + [.[0] | .Bucket="missing-da-replica"]' "$METIS_DA_ARCHIVE_CONFIG" > "$work/failed-archive.json"
  if METIS_DA_ARCHIVE_CONFIG="$work/failed-archive.json" publish_position publisher "$id" 0 "$api" "$route" "$el" > "$work/failed-archive.log" 2>&1; then
    echo "Published with an incomplete required DA replica" >&2
    exit 1
  fi
  rg -Fq 'archive missing-da-replica' "$work/failed-archive.log"
  rg -Fq 'Blob 0' "$work/failed-archive.log"
  test "$(cast nonce "$publisher" --block pending --rpc-url "$el")" == "$nonce"
fi
publish_position publisher "$id" all "$api" "$route" "$el" | tee "$work/$name.publication.json"
jq -e --argjson n "$count" '.state=="included" and .covered==$n and .count==$n' "$work/$name.publication.json" >/dev/null
bitmap=$(cast call --rpc-url "$el" "$(jq -er .address "$route")" 'publishedBitmap(bytes32)(uint256)' "$id")
node -e 'require("node:assert/strict").equal(BigInt(process.argv[1]), (1n << BigInt(process.argv[2])) - 1n)' "${bitmap%% *}" "$count"
cleanup; server=


# Export proof inputs after publication. A missing History Witness or proof
# preparation failure leaves the frozen publication available for retry.
if [[ $resume != true || ! -s "$work/$name.inputs.json" || ! -s "$work/$name.blobs" ]]; then
  "$METIS_DA_BIN" inputs export "$id" --route "$route" "${common[@]}" --blobs "$work/$name.blobs" > "$work/$name.inputs.tmp"
  mv "$work/$name.inputs.tmp" "$work/$name.inputs.json"
fi
