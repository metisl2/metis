#!/usr/bin/env bash
set -euo pipefail
work=$1
name=$2
through=$3
shift 3
export METIS_DA_BIN="$PWD/$work/metis-da"
resume=false
for flag in "$@"; do [[ $flag != --next ]] || resume=true; done
go build -o "$METIS_DA_BIN" ./cmd/metis-da
common=(--archive "$work/archive" --network "$work/source" --datadir "$work/producer")
route="$work/route.json"
server=
cleanup(){ if [[ -n "$server" ]]; then kill "$server"; wait "$server" || true; fi; }
trap cleanup EXIT

if [[ $resume != true || ! -s "$work/$name.batch.json" ]]; then
  "$METIS_DA_BIN" prepare "${common[@]}" --route "$route" --through "$through" "$@" > "$work/$name.batch.tmp"
  mv "$work/$name.batch.tmp" "$work/$name.batch.json"
fi
id=$(jq -ers 'if length == 1 then .[0].ID else error("range preparation requires exactly one sealed batch") end' "$work/$name.batch.json")
if [[ $resume != true || ! -s "$work/$name.inputs.json" || ! -s "$work/$name.blobs" ]]; then
  "$METIS_DA_BIN" range-input "$id" "$(jq -er .instance "$route")" "${common[@]}" --blobs "$work/$name.blobs" > "$work/$name.inputs.tmp"
  mv "$work/$name.inputs.tmp" "$work/$name.inputs.json"
fi
: > "$work/$name.listen"
"$METIS_DA_BIN" serve --archive "$work/archive" --listen 127.0.0.1:0 > "$work/$name.listen" &
server=$!
until [[ -s "$work/$name.listen" ]]; do kill -0 "$server"; sleep 0.1; done
count=$(jq '.Manifest.blobVersionedHashes|length' "$work/$name.batch.json")
for ((i=0;i<count;i++)); do
  "$METIS_DA_BIN" publish "$id" --index "$i" --prepared "http://$(cat "$work/$name.listen")" --key "$work/publisher.key" --el "$(jq -er .el0 "$work/sources.json")" --contract "$(jq -er .address "$route")" --journal "$work/journal"
done
cleanup; server=
