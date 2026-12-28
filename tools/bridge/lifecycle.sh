#!/usr/bin/env bash
set -euo pipefail
work=$1
export METIS_BRIDGE_RUN="$PWD/$work"
mkdir -p "$work/history"
step(){ METIS_BRIDGE_STEP="${1:-}" METIS_BRIDGE_SOURCE="${2:-}" go test -count=1 ./rpc -run '^TestBridgeLiveStep$'; }
settle(){
  local name=$1 checkpointName=$2 slot min=1
  if [[ -f "$work/current-origin.json" ]]; then min=$(jq -er .BeaconSlot "$work/current-origin.json"); fi
  node tools/genesis/register-checkpoint.mjs "$work" "settlement-$checkpointName" "$min"
  bash tools/da/prepare-range.sh "$work" "$name" "$(jq -er .H "$work/head.json")"
  node tools/da/accept-local.mjs "$work" "$name" "$checkpointName"
  slot=$(jq -er '.slot|tonumber' "$work/$name.accepted.json")
  node tools/genesis/register-checkpoint.mjs "$work" "settlement-$checkpointName" "$((slot+4))"
  node tools/da/accepted-evidence.mjs "$work" "$checkpointName" "$name"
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

mode=${2:-bridge}
if [[ $mode =~ ^(asset|eth|metis)$ ]]; then
  export METIS_BRIDGE_ASSET="$mode"
  step asset-deploy
  step asset-register
  settle asset-bootstrap next
  step asset-prepare-l1
  project "$(jq -er .block "$work/asset-prepared.json")"
  step asset-activate-l2
  settle asset-enabled next
  step asset-send-l1
  if [[ $mode == asset ]]; then
    jq -e '(.sends | map(.feeAmount)) == ["50000","60000"] and .fees == "110000"' "$work/asset-locked.json" >/dev/null
  fi
  project "$(jq -er .block "$work/asset-locked.json")"
  if [[ $mode == eth && ${METIS_BRIDGE_MIXED:-} != 1 ]]; then
    METIS_INDEX_SEALED="$PWD/$work" go test -count=1 -v ./executor/indexer -run '^TestEthereumSealedOpening$'
  fi
  step asset-deliver-l2
  settle asset-minted next
  step asset-burn
  step asset-retire
  if [[ $mode == asset ]]; then
    step asset-burn-v2
  fi
  settle asset-return next
  step asset-release
  if [[ $mode == asset ]]; then bash tools/bridge/reorg.sh "$work" asset-return; fi
  project "$(jq -er .block "$work/asset-l1-terminal.json")"
  step asset-refund-l2
  settle asset-refunded next
  step asset-audit
  last=asset-refunded
  if [[ $mode == asset ]]; then count=3; else count=2; fi
  snapshot=asset-minted
else
  step
  settle first first
  node tools/bridge/enable-l1-receive.mjs "$work"
  project "$(jq -er .block "$work/l1-receive.json")"

  if [[ $mode == bridge-penalty ]]; then
    step activate-routes
    step invalid-candidate
    settle penalty next
    jq -e '.PostOutbox.present and .PostOutbox.count == 0' "$work/penalty.inputs.json" >/dev/null
    export METIS_RECOVERY_APPROVAL="$PWD/$work/recovery-approval.json"
    (
      mv "$work/history" "$work/native-control"
      trap 'mv "$work/native-control" "$work/history"' EXIT
      bash tools/da/replay-finalized.sh "$work" penalty "$work/da-recovered" > "$work/da-recovered.json"
    )
    jq -e --slurpfile head "$work/head.json" --slurpfile accepted "$work/penalty.accepted.json" \
      '.Gap==null and .CommonHead==$head[0] and .TargetAcceptedID==$accepted[0].acceptedID' "$work/da-recovered.json" >/dev/null
    step extend-outbox
    METIS_BRIDGE_PENALTY="$PWD/$work" go test -tags metis_dev_recovery -count=1 -v ./rpc -run '^TestBridgePenaltyContinuation$' | tee "$work/bridge-penalty-continuation.log"
    grep -q '^--- PASS: TestBridgePenaltyContinuation (' "$work/bridge-penalty-continuation.log"
    exit
  elif [[ $mode == bridge-empty ]]; then
    # Accept the empty checkpoint, retain it for another NORMAL, then append nonce zero.
    step activate-routes
    settle empty next
    jq -e '.PostOutbox.present and .PostOutbox.count == 0 and .PostOutbox.root == ("0x" + ("0" * 64))' "$work/empty.inputs.json" >/dev/null
    step
    step extend-outbox
    settle one next
    snapshot=empty
    last=one
    count=1
  else
    step activate
    settle enabled first
    cp "$work/window/settlement-first.json" "$work/static-first-registration.json"
    slot=$(jq -er '.registration.Slot' "$work/static-first-registration.json")
    node tools/genesis/register-checkpoint.mjs "$work" settlement-first "$((slot+1))"
    node tools/da/accepted-evidence.mjs "$work" first enabled
    # Different checkpoints for the same record have identical static bytes.
    # Produce a second Accepted endpoint with the same Outbox for the alternative.
    step
    settle alternate next
    cp "$work/window/settlement-next.json" "$work/static-alternate-registration.json"
    step deliver-l1
    jq -e '(.l1Update and .l2Update) and .reduced == ["120000","1024"]' "$work/generic-limits.json" >/dev/null
    bash tools/bridge/reorg.sh "$work" alternate
    project "$(jq -er .block "$work/l1-send.json")"
    bash tools/bridge/joint-spending.sh "$work"
    step vault
    step audit
    settle next next
    step extend-outbox
    settle static-history next
    step static-history-audit
    last=static-history
    count=2
    snapshot=enabled
  fi
fi

go run ./cmd/metis-node replay signed --network "$work/source" --datadir "$work/independent" --records "$work/history" --through "$(jq -er .H "$work/head.json")" --expected-head "$work/head.json"
go test -count=1 -v ./rpc -run '^TestBridgeResourceArchive$' | tee "$work/bridge-resources.log"
grep -q '^--- PASS: TestBridgeResourceArchive (' "$work/bridge-resources.log"
if [[ $mode != bridge-empty ]]; then
  node tools/bridge/ethereum-resources.mjs "$work" > "$work/ethereum-resources.json"
  if [[ $mode == bridge ]]; then
    go test -count=1 ./rpc -run '^TestArchived(BatchGasRollback|ProofDuringBudgetPause)$'
  else
    go test -count=1 -v ./rpc -run '^TestArchivedRefundWallet$' | tee "$work/refund-wallet.log"
    grep -q '^--- PASS: TestArchivedRefundWallet (' "$work/refund-wallet.log"
    go test -count=1 -v ./sdk/bridgeclient -run '^Test(ArchivedEthereumRefund|UnindexedWalletRefund)$' | tee "$work/refund-state.log"
    grep -q '^--- PASS: TestArchivedEthereumRefund (' "$work/refund-state.log"
    grep -q '^--- PASS: TestUnindexedWalletRefund (' "$work/refund-state.log"
  fi
fi
cargo test --locked -p metis-execution-stf --test normal bridge_ranges -- --ignored
bash tools/da/replay-finalized.sh "$work" "$last" "$work/da-recovered" \
  --history "$work/history" > "$work/da-recovered.json"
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
  METIS_FROZEN_WORK="$PWD/$work" go test -count=1 ./executor/publication -run '^TestFrozenRouteAtFinalizedDeployment$'
fi
if [[ ${METIS_BRIDGE_MIXED:-} == 1 || $mode == metis ]]; then
  METIS_EXECUTOR_INDEX="$work/executor-ethereum" METIS_EXECUTOR_ARCHIVE="$work" go test -count=1 ./internal/executorrun -run '^TestSignedBridgeArchive$'
fi
if [[ $mode == bridge || $mode == metis || $mode == asset ]]; then
  if [[ $mode == asset ]]; then
    source tools/executor/static-store.sh
    trap m7_stop_store EXIT
  fi
  METIS_INDEX_ACCEPTED="$PWD/$work" METIS_INDEX_LIVE_DEMAND=1 go test -count=1 ./internal/executorrun -run '^TestAcceptedAbovePrimary$'
fi
