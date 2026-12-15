#!/usr/bin/env bash
# Publish a frozen root to two empty stores while the working account has zero spending authority.
set -euo pipefail
work=$1
rpc=$2
source tools/executor/static-stores.sh
trap m7_stop_stores EXIT
rejection_bucket=metis-m7-rejection
for store in "$M7_ORIGIN" "$M7_MIRROR"; do
  aws --endpoint-url "$store" s3api create-bucket --bucket "$rejection_bucket" >/dev/null
done
M7_BUCKET="$rejection_bucket" METIS_EXECUTOR_ARCHIVE="$(cd "$work" && pwd)" go test -count=1 ./executor/publication -run '^TestS3RejectedStageLeavesAcceptedKeyAvailable$'
dir=$(mktemp -d "$work/budget-pause.XXXXXX")
mkdir "$dir/inbox"
ref=$(jq -er .rootRef "$work/static-history-manifest.json")
height=$(jq -er .height "$work/static-history.accepted.json")
# The archived proof can exist before its registry transaction is Beacon-finalized.
accepted=$(jq -er .acceptedID "$work/static-history.accepted.json")
evidence=$(jq -er .evidence "$work/static-history-manifest.json")
checkpoint=0x$(od -An -N32 -v -tx1 "$work/static-stage/v1/finality/$accepted/$evidence.bin" | tr -d '[:space:]')
go run ./cmd/metis-executor proof verify-registration --work "$work" --checkpoint-id "$checkpoint" >/dev/null
jq -n --slurpfile m "$work/static-history-manifest.json" --arg h "$height" --arg stage "$work/static-stage" \
  '{manifest:$m[0],height:$h,stage:$stage}' > "$dir/inbox/$ref.json"
sender=$(jq -er .Domain.Sender "$work/executor-config.json")
nonce=$(cast nonce "$sender" --rpc-url "$rpc")
jq --arg rpc "$rpc" --arg journal "$dir/nonce" --argjson first "$nonce" \
  '.RPC=$rpc | .JournalRoot=$journal | .Domain.FirstNonce=$first | .Indexed=null' \
  "$work/executor-config.json" > "$dir/account.json"
jq '.MaxNetworkFeeWei=0 | .Indexed=false | .Tasks=[] | .Expires=(now + 900 | todateiso8601)' "$work/executor-permission.json" > "$dir/permission.json"
jq --arg db "$dir/index" --arg inbox "$dir/inbox" --arg rpc "$rpc" --arg a "$M7_ORIGIN" --arg b "$M7_MIRROR" \
  --arg cfg "$dir/account.json" --arg permit "$dir/permission.json" \
  '.Proof.Database=$db | .Proof.Inbox=$inbox | .Proof.RPC=$rpc | .Proof.Stores.Endpoints=[$a,$b]
   | .Execution={Config:$cfg}' "$work/history-executor-db.service.json" > "$dir/service.json"
go run ./cmd/metis-executor tx init --config "$dir/account.json"
if go run ./cmd/metis-executor run --permission "$dir/permission.json" --config "$dir/service.json" --once; then
  echo 'expected exhausted account budget' >&2
  exit 1
fi
jq -e --argjson n "$nonce" '.lastError=="budget" and .nextNonce==$n
  and .reservedWei=="0" and .pendingNonces==0' "$dir/nonce.status.json" >/dev/null
jq -e --argjson h "$height" '.lastError==null and .lastSuccessfulSync!=null and .metis.Head.H >= $h' "$dir/index.status.json" >/dev/null
tree=$(jq -er .tree "$work/static-history-manifest.json")
for store in "$M7_ORIGIN" "$M7_MIRROR"; do
  curl -fsS "$store/$M7_BUCKET/v1/trees/$tree/epochs/0/latest.json" | jq -e --arg ref "$ref" '.rootRef==$ref' >/dev/null
done
[[ $(cast nonce "$sender" --rpc-url "$rpc") == "$nonce" ]]
jq -n --arg rootRef "$ref" --argjson nonce "$nonce" '{rootRef:$rootRef,unchangedAccountNonce:$nonce,replicas:2}' > "$work/proof-during-budget-pause.json"
