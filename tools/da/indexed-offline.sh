#!/usr/bin/env bash
# Reuse a completed indexed-live run after its Ethereum nodes have stopped.
set -euo pipefail
work=${1:?Supply the directory printed by tools/da/indexed-live.sh}
export METIS_RECOVERY_APPROVAL="$(cd "$work" && pwd)/recovery-approval.json"
run=$(mktemp -d "$work/blob-fault.XXXXXX")
echo "$run"
# Check the exported Go heads against the records decoded from the five Batches.
verify=(cargo run --quiet --locked -p metis-da-blob --bin verify-da --)
"${verify[@]}" "$work/indexed.inputs.json" "$work/indexed.blobs" > "$run/verified.json"
reject_head() {
  jq "$1" "$work/indexed.inputs.json" > "$run/changed.inputs.json"
  if "${verify[@]}" "$run/changed.inputs.json" "$work/indexed.blobs" > "$run/changed.log" 2>&1; then
    echo "Verified inconsistent exported head: $1" >&2
    exit 1
  fi
  grep -Fq "$2" "$run/changed.log"
}
reject_head '.Parent.ConsensusRoot = .Post.ConsensusRoot' 'unexpected range, endpoint'
reject_head '.Prepared[1].Parent.ExecutionRoot = .Parent.ExecutionRoot' 'Prepared parent differs from replay'
reject_head '.Parent.E += 1 | .Prepared[0].Parent = .Parent' 'Prepared parent differs from replay'
reject_head '.Post.E += 1' 'Batch endpoint differs from replay'

source tools/executor/static-store.sh
cleanup() {
  if [[ -d "$run/native-control" ]]; then mv "$run/native-control" "$work/history"; fi
  m7_stop_store
}
trap cleanup EXIT
if [[ -d "$work/history" ]]; then mv "$work/history" "$run/native-control"; fi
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
    if ((h==4 && i==0)); then later="$key/blobs/0"; continue; fi
    cp "$work/$h.$i.blob" "$run/stage/$key/blobs/$i"
  done
done
upload=(aws --endpoint-url "$M7_ORIGIN" s3 cp --quiet)
"${upload[@]}" --recursive "$run/stage" "s3://$M7_BUCKET/audit/"
batch=$(jq -er .ID "$work/1.batch.json")
accepted=$(jq -er .acceptedID "$work/indexed.accepted.json")
replay=("$work/metis-node" replay finalized --network "$work/source" --route "$work/route.json"
  --accepted-id "$accepted" --through 5 --l1-evidence "$work/publication-evidence-indexed"
  --archive-config "$run/archive.json" --datadir "$run/node")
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
  test ! -e "$run/node/genesis"
done
jq -e '.Gap.Reason | contains("blob differs from Manifest")' "$run/corrupt.json" >/dev/null
"${upload[@]}" "$work/1.0.blob" "s3://$M7_BUCKET/audit/$first"
# H1–H3 are complete, but all five Batches share a single Accepted.
for fault in late-missing late-corrupt; do
  if [[ $fault == late-corrupt ]]; then
    "${upload[@]}" "$work/2.0.blob" "s3://$M7_BUCKET/audit/$later"
  fi
  if "${replay[@]}" > "$run/$fault.json" 2> "$run/$fault.log"; then
    echo "Replay accepted an incomplete Batch at H4" >&2
    exit 1
  fi
  jq -e --slurpfile batch "$work/4.batch.json" '
    .Gap.Height==4 and .Gap.BatchID==$batch[0].ID and .Gap.BlobIndex==0 and
    .CommonHead.H==0 and .VerifiedThrough==0
  ' "$run/$fault.json" >/dev/null
  test ! -e "$run/node/genesis"
done
jq -e '.Gap.Reason | contains("blob differs from Manifest")' "$run/late-corrupt.json" >/dev/null
"${upload[@]}" "$work/4.0.blob" "s3://$M7_BUCKET/audit/$later"
"${replay[@]}" > "$run/restored.json"
jq -e --arg id "$accepted" --slurpfile original "$work/da-recovered.json" --slurpfile head "$work/head.json" '
  .TargetAcceptedID==$id and .==$original[0] and .CommonHead==$head[0] and .VerifiedThrough==5 and .Gap==null
' "$run/restored.json" >/dev/null

# The five Batches share one Accepted. Start with all native proofs present
# on disposable nodes and verify independent recovery before removing any.
mv "$run/native-control" "$work/history"
METIS_INDEXED_RETENTION="$(cd "$work" && pwd)" go test -tags metis_dev_recovery -v -count=1 -timeout 20m \
  ./internal/noderun -run '^TestIndexedHistoryMaintenance$'
