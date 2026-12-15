#!/usr/bin/env bash
# Produce authenticated settlement and publish proofs for new wallet messages.
set -euo pipefail
work=$1
mode=$2
net(){ node tools/devnet/bridge-network.mjs "$work" "$@"; }
export METIS_L1_SOURCES="$PWD/$work/sources.json"
export AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test AWS_DEFAULT_REGION=us-east-1
unset AWS_SESSION_TOKEN AWS_PROFILE
mkdir -p "$work/history" "$work/window"
case "$mode" in
  executor) "$work/metis-executor" run --interval 3s --config "$work/executor.json" --permission "$work/permission.json"; exit ;;
esac
settle(){
  local name=$1 h part slot agreed=0 end
  [[ ! -f "$work/$name.complete" ]] || return 0
  if [[ ! -s "$work/$name.target" ]]; then net height > "$work/$name.target.tmp"; mv "$work/$name.target.tmp" "$work/$name.target"; fi
  h=$(cat "$work/$name.target")
  # The standalone replay reader verifies exactly the fixed target, independently of live block production.
  if [[ ! -s "$work/$name.accepted.json" || ! -s "$work/$name.inputs.json" ]]; then
    net export "$h"
    "$work/metis-node" replay signed --resume --network "$work/source" --records "$work/history" --datadir "$work/producer" --through "$h"
    while (( agreed < h )); do
      part="$name-part-$agreed"
      if [[ ! -s "$work/$part.accepted.json" ]]; then
        bash tools/da/prepare-range.sh "$work" "$part" "$h" --next
        if [[ ! -s "$work/$part.checkpoint.json" ]]; then
          node tools/genesis/register-checkpoint.mjs "$work" settlement-gloas --range "$part"
          cp "$work/window/settlement-gloas.json" "$work/$part.checkpoint.tmp"
          mv "$work/$part.checkpoint.tmp" "$work/$part.checkpoint.json"
        fi
        node tools/da/accept-local.mjs "$work" "$part" gloas --resume
      fi
      end=$(jq -er '.height' "$work/$part.accepted.json")
      (( end > agreed && end <= h ))
      if (( end == h )); then
        for suffix in inputs accepted; do
          cp "$work/$part.$suffix.json" "$work/$name.$suffix.tmp"
          mv "$work/$name.$suffix.tmp" "$work/$name.$suffix.json"
        done
        break
      fi
      # The next batch derives its parent from the independent reference pair, which may still see the previous head.
      until (( $(node tools/da/derive.mjs "$work/route.json" "$work/source" --anchor | jq -er '.accepted.H | tonumber') >= end )); do sleep 2; done
      agreed=$end
    done
  fi
  slot=$(jq -er '.slot|tonumber' "$work/$name.accepted.json")
  node tools/genesis/register-checkpoint.mjs "$work" settlement-gloas "$((slot+4))"
  if [[ "$name" == user-* ]] && ! jq -e .refund "$work/pending-settlement.json" >/dev/null; then
    node tools/da/accepted-evidence.mjs "$work" gloas "$name" --wallet-finality
  else
    node tools/da/accepted-evidence.mjs "$work" gloas "$name"
  fi
  touch "$work/$name.complete"
}
case "$mode" in
  setup)
    for kind in asset eth metis; do
      export METIS_BRIDGE_ASSET="$kind"
      if [[ "$kind" == asset ]]; then net stage asset-deploy; fi
      net stage asset-register
    done
    settle asset-bootstrap
    node tools/bridge/enable-l1-receive.mjs "$work" asset-bootstrap
    for kind in asset eth metis; do METIS_BRIDGE_ASSET="$kind" net stage asset-prepare-l1; done
    target=$(cast rpc --rpc-url "$(jq -er .el1 "$work/sources.json")" eth_getBlockByHash "$(jq -er .block "$work/asset-prepared.json")" false | jq -er .number)
    net wait-origin "$target"
    for kind in asset eth metis; do METIS_BRIDGE_ASSET="$kind" net stage asset-activate-l2; done
    net stage activate-routes
    settle asset-enabled
    for kind in asset eth metis; do
      if [[ "$kind" == eth ]]; then METIS_BRIDGE_MIXED=1 METIS_BRIDGE_ASSET="$kind" net stage asset-enable-l1
      else METIS_BRIDGE_ASSET="$kind" net stage asset-enable-l1; fi
    done
    touch "$work/routes-ready"
    ;;
  publish)
    round(){
      if [[ ! -s "$work/pending-settlement.json" ]]; then net pending; fi
      [[ -s "$work/pending-settlement.json" ]] || return 0
      height=$(jq -er .height "$work/pending-settlement.json")
      name="user-$height"
      echo "$height" > "$work/$name.target"
      settle "$name"
      if jq -e .publish "$work/pending-settlement.json" >/dev/null; then
        accepted=$(jq -er .acceptedID "$work/$name.accepted.json")
        node tools/genesis/register-checkpoint.mjs "$work" supply-executor "$accepted"
      fi
      mv "$work/pending-settlement.json" "$work/last-settlement.json"
    }
    # Run one durable work item in a new shell so errexit propagates through every nested command.
    while :; do
      if [[ ${BRIDGE_SINGLE_ROUND:-} == 1 ]]; then round; exit; fi
      BRIDGE_SINGLE_ROUND=1 bash "$0" "$work" publish || echo 'Settlement pending; retrying stored target' >&2
      sleep 4
    done
    ;;
  *) exit 2 ;;
esac
