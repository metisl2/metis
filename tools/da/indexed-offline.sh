#!/usr/bin/env bash
# Reuse a completed indexed-live run after its Ethereum nodes have stopped.
set -euo pipefail
work=${1:?Supply the directory printed by tools/da/indexed-live.sh}
run=$(mktemp -d "$work/blob-fault.XXXXXX")
echo "$run"
source tools/executor/static-store.sh
trap m7_stop_store EXIT
jq -n --arg bucket "$M7_BUCKET" --arg endpoint "$M7_ORIGIN" \
  '{Bucket:$bucket,Endpoint:$endpoint,Region:"us-east-1",Prefix:"audit"}' > "$run/archive.json"
# Only inject faults into the disposable local bucket. Leave the exports intact.
for h in {1..5}; do
  key=$(jq -er '.Manifest.networkInstanceId+"/"+.ID' "$work/$h.batch.json")
  mkdir -p "$run/stage/$key/blobs"
  cp "$work/$h.abi" "$run/stage/$key/manifest.abi"
  count=$(jq -er '.BlobVersionedHashes|length' "$work/$h.batch.json")
  for ((i=0; i<count; i++)); do
    if ((h==1 && i==0)); then first="$key/blobs/0"; continue; fi
    cp "$work/$h.$i.blob" "$run/stage/$key/blobs/$i"
  done
done
upload=(aws --endpoint-url "$M7_ORIGIN" s3 cp --quiet)
"${upload[@]}" --recursive "$run/stage" "s3://$M7_BUCKET/audit/"
batch=$(jq -er .ID "$work/1.batch.json")
accepted=$(jq -er .acceptedID "$work/indexed.accepted.json")
replay=("$work/metis-node" replay finalized --network "$work/source" --route "$work/route.json"
  --accepted-id "$accepted" --through 5 --l1-evidence "$work/publication-evidence-indexed"
  --history "$work/history" --archive-config "$run/archive.json" --datadir "$run/node")
for fault in missing corrupt; do
  if [[ $fault == corrupt ]]; then
    "${upload[@]}" "$work/2.0.blob" "s3://$M7_BUCKET/audit/$first"
    replay+=(--resume)
  fi
  if "${replay[@]}" > "$run/$fault.json" 2> "$run/$fault.log"; then
    echo "Replay accepted a $fault Blob" >&2
    exit 1
  fi
  jq -e --arg batch "$batch" '
    .Gap.Height==1 and .Gap.BatchID==$batch and .Gap.BlobIndex==0 and
    .CommonHead.H==0 and .VerifiedThrough==0
  ' "$run/$fault.json" >/dev/null
done
jq -e '.Gap.Reason | contains("blob differs from Manifest")' "$run/corrupt.json" >/dev/null
"${upload[@]}" "$work/1.0.blob" "s3://$M7_BUCKET/audit/$first"
"${replay[@]}" > "$run/restored.json"
jq -e --slurpfile original "$work/da-recovered.json" --slurpfile head "$work/head.json" '
  .==$original[0] and .CommonHead==$head[0] and .VerifiedThrough==5 and .Gap==null
' "$run/restored.json" >/dev/null
