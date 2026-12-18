#!/usr/bin/env bash
set -euo pipefail
work=$1
rpc=$2
source tools/executor/static-stores.sh
trap m7_stop_stores EXIT
range=${3:-enabled}
stage="$work/static-stage"
height=$(jq -er .height "$work/$range.accepted.json")
fork=fulu
if [[ $range != enabled ]]; then fork=gloas; fi
checkpoint=$(jq -er .id "$work/window/settlement-$fork.json")
db="$work/executor-db"
if [[ $range == static-history ]]; then db="$work/history-executor-db"; fi
# A new ephemeral S3 pair must use its own publication ledger on a gate retry.
if [[ -e $db.publication ]]; then db="$(mktemp -d "$work/static-retry.XXXXXX")/index"; fi
export METIS_EXECUTOR_INBOX="$db.inbox"
service="$db.service.json"
jq -n --arg db "$db" --arg inbox "$METIS_EXECUTOR_INBOX" --arg work "$work" --arg rpc "$rpc" \
  --arg origin "$M7_ORIGIN" --arg mirror "$M7_MIRROR" --arg bucket "$M7_BUCKET" \
  '{Proof:{Database:$db, Inbox:$inbox, Network:($work+"/source"), Contracts:"contracts/out", RPC:$rpc, CollectSeconds:0, Stores:{Region:"us-east-1",Endpoints:[$origin,$mirror],Buckets:[$bucket,$bucket]}}}' > "$service"
publish() {
  local manifest=$1
  shift
  node tools/bridge/stage-root.mjs "$work" "$range" "$checkpoint" "$stage" "$manifest" "$@"
  go run ./cmd/metis-executor run --config "$service" --once
}
if [[ $range == asset-return ]]; then
  while IFS= read -r instance; do
    manifest="$work/static-$instance.json"
    publish "$manifest" "$instance" 0 "$rpc"
  done < <(jq -er '.outboxInstances.m2e[].id' "$work/bridge.json")
elif [[ $range == static-history ]]; then
  range=enabled height=$(jq -er .height "$work/enabled.accepted.json") checkpoint=$(jq -er .id "$work/static-first-registration.json") publish "$work/static-manifest.json"
  publish "$work/static-history-manifest.json"
  tree=$(jq -er .tree "$work/static-history-manifest.json")
  catalog="v1/trees/$tree/epochs/0/roots"
  aws --endpoint-url "$M7_MIRROR" s3api delete-object --bucket "$M7_BUCKET" --key "$catalog/index.json" >/dev/null
  [[ $(curl -sS -o /dev/null -w '%{http_code}' "$M7_MIRROR/$M7_BUCKET/$catalog/index.json") == 404 ]]
  go run ./cmd/metis-executor publication rebuild --config "$service"
else
  checkpoint=$(jq -er .id "$work/static-first-registration.json") publish "$work/static-manifest.json"
  range=alternate checkpoint=$(jq -er .id "$work/static-alternate-registration.json") publish "$work/static-alternate.json"
  # Fault injection is confined to the freshly created local mirror.
  tree=$(jq -er .tree "$work/static-manifest.json")
  key="v1/trees/$tree/epochs/0/messages/0"
  catalog="v1/trees/$tree/epochs/0/roots"
  page=$(curl -fsS "$M7_MIRROR/$M7_BUCKET/$catalog/index.json" | jq -er .page)
  aws --endpoint-url "$M7_MIRROR" s3api delete-object --bucket "$M7_BUCKET" --key "$catalog/pages/$page.json" >/dev/null
  aws --endpoint-url "$M7_MIRROR" s3api delete-object --bucket "$M7_BUCKET" --key "$key" >/dev/null
  [[ $(curl -sS -o /dev/null -w '%{http_code}' "$M7_MIRROR/$M7_BUCKET/$key") == 404 ]]
  go run ./cmd/metis-executor publication publish --repair --network "$work/source" --db "$db" --height "$height" --stage "$stage" \
    --manifest "$work/static-manifest.json" --origin "$M7_ORIGIN" --mirror "$M7_MIRROR" \
    --origin-bucket "$M7_BUCKET" --mirror-bucket "$M7_BUCKET"
  curl -fsS "$M7_ORIGIN/$M7_BUCKET/$key" > "$db.origin.bin"
  curl -fsS "$M7_MIRROR/$M7_BUCKET/$key" > "$db.mirror.bin"
  cmp "$db.origin.bin" "$db.mirror.bin"
  curl -fsS "$M7_MIRROR/$M7_BUCKET/$catalog/pages/$page.json" | jq -e .rootRef >/dev/null
fi
node tools/bridge/static-delivery.mjs "$work" "$M7_ORIGIN/$M7_BUCKET/" "$M7_MIRROR/$M7_BUCKET/" "$range"
