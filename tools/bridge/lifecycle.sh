#!/usr/bin/env bash
set -euo pipefail
work=$1
export METIS_BRIDGE_RUN="$PWD/$work"
mkdir -p "$work/history"
step(){ METIS_BRIDGE_STEP="${1:-}" METIS_BRIDGE_SOURCE="${2:-}" go test -count=1 ./rpc -run '^TestBridgeLiveStep$'; }
settle(){
  local name=$1 fork=$2 slot min=1
  if [[ -f "$work/current-origin.json" ]]; then min=$(jq -er .BeaconSlot "$work/current-origin.json"); fi
  node tools/genesis/register-checkpoint.mjs "$work" "settlement-$fork" "$min"
  bash tools/da/prepare-range.sh "$work" "$name" "$(jq -er .H "$work/head.json")"
  node tools/da/accept-local.mjs "$work" "$name" "$fork"
  slot=$(jq -er '.slot|tonumber' "$work/$name.accepted.json")
  node tools/genesis/register-checkpoint.mjs "$work" "settlement-$fork" "$((slot+4))"
  node tools/da/accepted-evidence.mjs "$work" "$fork" "$name"
}
project(){
  local target=$1 count=0 target_number el exported filename block deadline remaining
  mkdir -p "$work/observations"
  el=$(jq -er .el1 "$work/sources.json")
  # The receipt comes from el0. Its block may still be propagating to el1.
  deadline=$((SECONDS + 30))
  while (( (remaining = deadline - SECONDS) > 0 )); do
    block=$(cast rpc --rpc-url "$el" --rpc-timeout "$remaining" eth_getBlockByHash "$target" false)
    if [[ $block != null ]] || (( SECONDS >= deadline )); then break; fi
    sleep 1
  done
  if (( SECONDS >= deadline )); then
    echo "Reference EL did not receive bridge block $target within 30 seconds" >&2
    return 1
  fi
  target_number=$(jq -er --arg target "$target" 'select(.hash == $target) | .number' <<< "$block")
  target_number=$((target_number))
  if [[ -f "$work/current-origin.json" ]]; then
    count=$(find "$work/observations" -name '*.history.json' | wc -l)
  fi
  while [[ ! -s "$work/current-origin.json" ]] || (( $(jq -er .Number "$work/current-origin.json") < target_number )); do
    count=$((count+1))
    exported=$(mktemp -d "$work/.l1-project.XXXXXX")
    filename=$(printf '%06d.history.json' "$count")
    go run ./tools/devnet/l1-history --network "$work/source" --l1-history-dir "$work/observations-db" --seed-source-anchor \
      --l1-references "$work/sources.json" --count "$count" --output "$exported/history" > "$exported/tip.json"
    step "" "$PWD/$exported/history/$filename"
    mv "$exported/history/$filename" "$work/observations/$filename"
    mv "$exported/tip.json" "$work/current-origin.json"
    rm -r -- "$exported"
  done
  step
}

last=gloas
snapshot=enabled
mode=${2:-bridge}
count=1
if [[ $mode =~ ^(asset|eth|metis)$ ]]; then
  export METIS_BRIDGE_ASSET="$mode"
  step asset-deploy
  step asset-register
  settle asset-bootstrap gloas
  step asset-prepare-l1
  project "$(jq -er .block "$work/asset-prepared.json")"
  step asset-activate-l2
  settle asset-enabled gloas
  step asset-send-l1
  project "$(jq -er .block "$work/asset-locked.json")"
  if [[ $mode == eth && ${METIS_BRIDGE_MIXED:-} != 1 ]]; then
    METIS_INDEX_SEALED="$PWD/$work" go test -count=1 -v ./executor/indexer -run '^TestEthereumSealedOpening$'
  fi
  if [[ $mode == asset ]]; then
    hub=$(jq -er .l1Hub "$work/bridge.json")
    endpoint=$(jq -er .el1 "$work/sources.json")
    implementation=$(cast implementation --rpc-url "$endpoint" "$hub")
    expected=$(jq -er .Hub.Implementation.Account "$work/bridge.json")
    [[ $(cast to-check-sum-address "$expected") == $(cast to-check-sum-address "$implementation") ]]
    if refusal=$(node tools/bridge/upgrade-proxy.mjs "$work" hub 2>&1); then exit 1; fi
    [[ $refusal == "L1 Hub upgrade refused: the L2 Dispatcher pins its implementation at Genesis." ]]
    [[ $(cast implementation --rpc-url "$endpoint" "$hub") == "$implementation" ]]
  fi
  step asset-deliver-l2
  settle asset-minted gloas
  step asset-burn
  if [[ $mode == asset || $mode == eth ]]; then node tools/bridge/upgrade-proxy.mjs "$work"; fi
  step asset-retire
  if [[ $mode == asset ]]; then
    activation=$(jq -er .GenericBridge.L2Transition.ActivationBlock "$work/source/manifest.json")
    (( $(jq -er .E "$work/head.json") < activation ))
    while (( $(jq -er .E "$work/head.json") < activation )); do step; done
    step asset-successor-burn
  fi
  settle asset-return gloas
  step asset-release
  if [[ $mode == asset ]]; then bash tools/bridge/reorg.sh "$work" asset-return; fi
  last=asset-return
  project "$(jq -er .block "$work/asset-l1-terminal.json")"
  step asset-refund-l2
  settle asset-refunded gloas
  step asset-audit
  last=asset-refunded
  if [[ $mode != asset ]]; then count=2; fi
  snapshot=asset-minted
else
step
settle fulu fulu
node tools/bridge/enable-l1-receive.mjs "$work"
project "$(jq -er .block "$work/l1-receive.json")"
step activate
settle enabled fulu
cp "$work/window/settlement-fulu.json" "$work/static-first-registration.json"
slot=$(jq -er '.registration.Slot' "$work/static-first-registration.json")
node tools/genesis/register-checkpoint.mjs "$work" settlement-fulu "$((slot+1))"
node tools/da/accepted-evidence.mjs "$work" fulu enabled
# Different checkpoints for the same record have identical static bytes.
# Produce a second Accepted endpoint with the same Outbox for the alternative.
step
settle alternate gloas
cp "$work/window/settlement-gloas.json" "$work/static-alternate-registration.json"
step deliver-l1
bash tools/bridge/reorg.sh "$work" alternate
project "$(jq -er .block "$work/l1-send.json")"
bash tools/bridge/joint-spending.sh "$work"
step claim
step audit
settle gloas gloas
step extend-outbox
settle static-history gloas
step static-history-audit
last=static-history
count=2
fi
go run ./cmd/metis-node replay signed --network "$work/source" --datadir "$work/independent" --records "$work/history" --through "$(jq -er .H "$work/head.json")" --expected-head "$work/head.json"
if [[ $mode == bridge ]]; then
  go test -count=1 ./rpc -run '^TestArchived(FeeClaimWallet|BatchGasRollback|ProofDuringBudgetPause)$'
else
  go test -count=1 ./rpc -run '^TestArchivedRefundWallet$'
  go test -count=1 ./sdk/bridgeclient -run '^TestArchivedEthereumRefund$'
fi
cargo test --locked -p metis-execution-stf --test normal bridge_ranges -- --ignored
bash tools/da/replay-finalized.sh "$work" "$last" "$work/da-recovered" > "$work/da-recovered.json"
cp "$work/$last.verified-publication.json" "$work/bridge-replay-publication.json"
jq -e --slurpfile head "$work/head.json" --slurpfile accepted "$work/$last.accepted.json" '
  .CommonHead==$head[0] and .TargetAcceptedID==$accepted[0].acceptedID and .Gap==null
' "$work/da-recovered.json" >/dev/null
jq -e --argjson count "$count" --slurpfile inputs "$work/$last.inputs.json" '
  .Accepted.Outbox == $inputs[0].PostOutbox and .Accepted.Outbox.present and .Accepted.Outbox.count == $count
' "$work/bridge-replay-publication.json" >/dev/null
bash tools/bridge/snapshot.sh "$work" "$snapshot"
if [[ $mode == asset ]]; then
  bash tools/bridge/snapshot.sh "$work" asset-return
fi
if [[ $mode == bridge ]]; then
  bash tools/bridge/worker-recovery.sh "$work"
  bash tools/bridge/origin-eviction.sh "$work"
  METIS_FROZEN_WORK="$PWD/$work" go test -count=1 ./internal/executorrun -run '^TestFrozenRouteAtFinalizedDeployment$'
fi
if [[ ${METIS_BRIDGE_MIXED:-} == 1 || $mode == metis ]]; then
  METIS_EXECUTOR_INDEX="$work/executor-ethereum" METIS_EXECUTOR_ARCHIVE="$work" go test -count=1 ./internal/executorrun -run '^TestSignedBridgeArchive$'
fi
if [[ $mode == bridge || $mode == metis || $mode == asset ]]; then
  if [[ $mode == asset ]]; then
    source tools/executor/static-stores.sh
    trap m7_stop_stores EXIT
  fi
  METIS_INDEX_ACCEPTED="$PWD/$work" METIS_INDEX_LIVE_DEMAND=1 go test -count=1 ./internal/executorrun -run '^TestAcceptedAbovePrimary$'
fi
