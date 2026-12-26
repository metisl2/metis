#!/usr/bin/env bash
set -euo pipefail
work=$1
export METIS_DA_BIN="$PWD/$work/metis-da"
source tools/da/archive-fixture.sh "$work"
endpoint=$(jq -er '.Endpoint+"/"+.Bucket' "$METIS_DA_ARCHIVE_CONFIG")
ids=()
for h in {1..5}; do
  file="$work/$h.batch.json"
  id=$(jq -er .ID "$file")
  ids+=("$id")
  url="$endpoint/$(jq -er .Manifest.networkInstanceId "$file")/$id"
  fetch=(curl -fsS --aws-sigv4 aws:amz:us-east-1:s3 --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY")
  "${fetch[@]}" "$url/manifest.abi" > "$work/$h.abi"
  count=$(jq '.BlobVersionedHashes|length' "$file")
  for ((i=0;i<count;i++)); do
    "${fetch[@]}" "$url/blobs/$i" > "$work/$h.$i.blob"
  done
done
node tools/da/indexed-carriers.mjs "$work"
echo 'V8-A passed'
"$work/metis-da" inputs export "${ids[@]}" --route "$work/route.json" --archive "$work/archive" --network "$work/source" --datadir "$work/producer" --blobs "$work/indexed.blobs" > "$work/indexed.inputs.json"
jq -e --slurpfile batches "$work"/1.batch.json '(.Prepared|length)==5 and .Prepared[0].ID==$batches[0].ID' "$work/indexed.inputs.json"
node tools/genesis/register-checkpoint.mjs "$work" settlement-first --range indexed
node tools/da/accept-local.mjs "$work" indexed first
jq -e --slurpfile inputs "$work/indexed.inputs.json" '.height==5 and .batches==[$inputs[0].Prepared[].ID]' "$work/indexed.accepted.json"
accepted=$(jq -er .acceptedID "$work/indexed.accepted.json")
node tools/genesis/register-checkpoint.mjs "$work" consume-accepted "$accepted"
jq -e .checkpoint "$work/window/accepted-$accepted.json" > "$work/window/settlement-first.json"
node tools/da/accepted-evidence.mjs "$work" first indexed
mv "$work/history" "$work/native-control"
trap 'mv "$work/native-control" "$work/history"' EXIT
bash tools/da/replay-finalized.sh "$work" indexed "$work/da-recovered" > "$work/da-recovered.json"
jq -e --slurpfile head "$work/head.json" --arg id "$accepted" '.CommonHead==$head[0] and .TargetAcceptedID==$id and .Gap==null' "$work/da-recovered.json"
mv "$work/native-control" "$work/history"
trap - EXIT
METIS_SETTLED_ANCHORS="$PWD/$work" go test -v -count=1 ./node -run '^TestSettledAnchorCarriers$'
echo 'V8-B passed'
