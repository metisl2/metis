#!/usr/bin/env bash
set -euo pipefail
work=$1
name=$2
through=$3
shift 3
source tools/da/archive-fixture.sh "$work"
export METIS_SUBMITTER_BIN="$PWD/$work/metis-submitter"
resume=false
for flag in "$@"; do [[ $flag != --next ]] || resume=true; done
go build -o "$METIS_SUBMITTER_BIN" ./cmd/metis-submitter
common=(--archive "$work/archive" --network "$work/source" --datadir "$work/producer")
route="$work/route.json"
server=
cleanup(){ if [[ -n "$server" ]]; then kill "$server"; wait "$server" || true; fi; }
trap cleanup EXIT

if [[ $resume != true || ! -s "$work/$name.batch.json" ]]; then
  "$METIS_SUBMITTER_BIN" prepare "${common[@]}" --route "$route" --through "$through" "$@" > "$work/$name.batch.tmp"
  mv "$work/$name.batch.tmp" "$work/$name.batch.json"
fi
id=$(jq -ers 'if length == 1 then .[0].ID else error("range preparation requires exactly one sealed batch") end' "$work/$name.batch.json")
: > "$work/$name.listen"
"$METIS_SUBMITTER_BIN" serve --archive "$work/archive" --listen 127.0.0.1:0 > "$work/$name.listen" &
server=$!
until [[ -s "$work/$name.listen" ]]; do kill -0 "$server"; sleep 0.1; done
count=$(jq '.BlobVersionedHashes|length' "$work/$name.batch.json")
pub=("$METIS_SUBMITTER_BIN" publish "$id" --prepared "http://$(cat "$work/$name.listen")" --key "$work/publisher.key" --el "$(jq -er .el0 "$work/sources.json")" --route "$route" --network "$work/source" --journal "$work/journal")
if [[ ${METIS_CHECK_ARCHIVE_GATE:-0} == 1 && $name == fulu ]]; then
  el=$(jq -er .el0 "$work/sources.json")
  publisher=$(cd tools && node --input-type=module - "../$work/publisher.key" <<'JS'
import { readFileSync } from "node:fs";
import { privateKeyToAccount } from "viem/accounts";
process.stdout.write(privateKeyToAccount("0x" + readFileSync(process.argv[2], "utf8").trim()).address);
JS
  )
  nonce=$(cast nonce "$publisher" --block pending --rpc-url "$el")
  jq '. + [.[0] | .Bucket="missing-da-replica"]' "$METIS_DA_ARCHIVE_CONFIG" > "$work/failed-archive.json"
  if "${pub[@]}" --archive-config "$work/failed-archive.json" > "$work/failed-archive.log" 2>&1; then
    echo "Published with an incomplete required DA replica" >&2
    exit 1
  fi
  rg 'archive missing-da-replica.*Blob 0' "$work/failed-archive.log" >/dev/null
  test "$(cast nonce "$publisher" --block pending --rpc-url "$el")" == "$nonce"
fi
for ((i=0;i<count;i++)); do
  "${pub[@]}" --index "$i" --archive-config "$METIS_DA_ARCHIVE_CONFIG"
done
cleanup; server=


# Export proof inputs after publication. A missing History Witness or proof
# preparation failure leaves the frozen publication available for retry.
if [[ $resume != true || ! -s "$work/$name.inputs.json" || ! -s "$work/$name.blobs" ]]; then
  "$METIS_SUBMITTER_BIN" range-input "$id" --route "$route" "${common[@]}" --blobs "$work/$name.blobs" > "$work/$name.inputs.tmp"
  mv "$work/$name.inputs.tmp" "$work/$name.inputs.json"
fi
