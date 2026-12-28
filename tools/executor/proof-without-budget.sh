#!/usr/bin/env bash
# Publish after a rejected stage while the working account has zero spending authority.
set -euo pipefail
work=$1
rpc=$2
source tools/executor/static-store.sh
trap m7_stop_store EXIT
METIS_EXECUTOR_ARCHIVE="$(cd "$work" && pwd)" node tools/run-go-tests.mjs ./executor/publication TestS3RejectedStageLeavesAcceptedKeyAvailable
dir=$(mktemp -d "$work/budget-pause.XXXXXX")
mkdir "$dir/inbox"
ref=$(jq -er .rootRef "$work/static-history-manifest.json")
tree=$(jq -er .tree "$work/static-history-manifest.json")
latest="$M7_ORIGIN/$M7_BUCKET/v1/trees/$tree/epochs/0/latest.json"
[[ $(curl -sS -o /dev/null -w '%{http_code}' "$latest") == 404 ]]
height=$(jq -er .height "$work/static-history.accepted.json")
accepted=$(jq -er .acceptedID "$work/static-history.accepted.json")
node --input-type=module -e 'import {verifiedCheckpoint} from "./tools/da/native.mjs";verifiedCheckpoint(...process.argv.slice(1))' "$work" "$accepted"
jq -n --slurpfile m "$work/static-history-manifest.json" --arg h "$height" --arg stage "$work/static-stage" \
  '{manifest:$m[0],height:$h,stage:$stage}' > "$dir/inbox/$ref.json"
sender=$(jq -er .Domain.Sender "$work/executor-config.json")
nonce=$(cast nonce "$sender" --rpc-url "$rpc")
jq --arg rpc "$rpc" --arg journal "$dir/nonce" --argjson first "$nonce" \
  '.RPC=$rpc | .JournalRoot=$journal | .Domain.FirstNonce=$first | .Indexed=null' \
  "$work/executor-config.json" > "$dir/account.json"
jq '.MaxNetworkFeeWei=0 | .Indexed=false | .Tasks=[] | .Expires=(now + 900 | todateiso8601)' "$work/executor-permission.json" > "$dir/permission.json"
jq --arg db "$dir/index" --arg inbox "$dir/inbox" --arg rpc "$rpc" --arg origin "$M7_ORIGIN" \
  --arg cfg "$dir/account.json" --arg permit "$dir/permission.json" \
  '.Proof.Database=$db | .Proof.Inbox=$inbox | .Proof.RPC=$rpc | .Proof.Store.Endpoint=$origin
   | .Execution={Config:$cfg}' "$work/history-executor-db.service.json" > "$dir/service.json"
go run ./cmd/metis-executor tx init --config "$dir/account.json"
if go run ./cmd/metis-executor run --permission "$dir/permission.json" --config "$dir/service.json" --once; then
  echo 'expected exhausted account budget' >&2
  exit 1
fi
jq -e --argjson n "$nonce" '.lastError=="budget" and .nextNonce==$n
  and .reservedWei=="0" and .pendingNonces==0' "$dir/nonce.status.json" >/dev/null
jq -e --argjson h "$height" '.lastError==null and .lastSuccessfulSync!=null and .metis.Head.H >= $h' "$dir/index.status.json" >/dev/null
curl -fsS "$latest" | jq -e --arg ref "$ref" '.rootRef==$ref' >/dev/null
[[ $(cast nonce "$sender" --rpc-url "$rpc") == "$nonce" ]]
jq -n --arg rootRef "$ref" --argjson nonce "$nonce" '{rootRef:$rootRef,unchangedAccountNonce:$nonce}' > "$work/proof-during-budget-pause.json"
