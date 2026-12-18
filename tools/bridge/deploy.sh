#!/usr/bin/env bash
# Freeze the mutually referenced L1 routes and the L2 Genesis before funding a live local bridge.
set -euo pipefail
work=$1
if ! jq -e '.GenericBridge.Settlement.Proxy.Account and .GenericBridge.Hub.Proxy.Account' "$work/source/manifest.json" >/dev/null; then
  probe=$(mktemp -d "$work/deploy.XXXXXX")
  mkdir "$probe/source"
  cp "$work/source/"{manifest.json,authority.json,evidence.json,commitments.json,execution.l2state} "$probe/source/"
  for runtime in "$work/source"/0x*.bin; do
    if [[ -f "$runtime" ]]; then cp "$runtime" "$probe/source/"; fi
  done
  el=$(jq -er .el0 "$work/sources.json")
  anvil --host 127.0.0.1 --port 0 --fork-url "$el" --chain-id 754157 --hardfork osaka >"$probe/fork.log" 2>&1 &
  fork_pid=$!
  trap 'kill "$fork_pid" 2>/dev/null || true; wait "$fork_pid" || true' EXIT
  until listen=$(sed -n 's/^Listening on //p' "$probe/fork.log") && [[ -n "$listen" ]]; do kill -0 "$fork_pid"; sleep 0.1; done
  jq --arg url "http://$listen" '.el0=$url|.el1=$url' "$work/sources.json" > "$probe/sources.json"
  genesis=(go run ./cmd/metis-node genesis)
  # The bridge profile is a new development instance built from the same L1 evidence.
  go run ./tools/devnet/command manifest --network "$work/l2-bridge-genesis" --template "$work/source/manifest.json"

  # Probe with the actual disabled runtimes. Their upgraded hashes are initializer
  # storage, so they do not affect either approved L1 implementation's bytecode.
  "${genesis[@]}" inspect code-hashes --network "$probe/source" > "$probe/core-code.json"
  jq --arg kind "${2:-bridge}" 'if $kind == "metis" then .LiquidGwei -= (600000000 - .ReserveGwei) | .ReserveGwei=600000000 else . end | .GenericBridge={L1ChainID:754157,Owner:.LiquidRecipient,L1OutboxInstance:"0x0000000000000000000000000000000000000000000000000000000000000001",L2OutboxInstance:"0x0000000000000000000000000000000000000000000000000000000000000002",EpochCapacity:(if $kind=="eth" or $kind=="metis" then 1 elif $kind=="bridge" then 3 else 300 end),MaxTargetGas:160000,MaxDataBytes:4096,FixedFeeWei:13} | if $kind=="asset" then .GenericBridge.L2Transition={SuccessorInstance:"0x0000000000000000000000000000000000000000000000000000000000000003",SuccessorCapacity:7,ActivationBlock:40} else . end' "$work/l2-bridge-genesis/manifest.json" > "$probe/profile.json"
  node tools/da/deploy-local.mjs "$probe" "$probe/profile.json"
  node tools/bridge/deploy-l1.mjs "$probe" "$probe/profile.json" "$probe/core-code.json" "${2:-bridge}" > "$probe/bridge.json"
  approved="$probe/approved"
  mkdir "$approved"
  cp "$work/source/"{authority,evidence}.json "$approved/"
  jq --slurpfile settlement "$probe/settlement-deployment/plan.json" --slurpfile bridge "$probe/bridge-deployment/plan.json" \
    '.GenericBridge += ($settlement[0].genesisBindings + $bridge[0].genesisBindings)' "$probe/profile.json" > "$approved/manifest.json"
  if [[ ${2:-} == asset || ${2:-} == eth ]]; then
    node tools/bridge/upgrade-proxy.mjs "$probe" prepare
    cp "$probe/receiver-init.hex" "$work/receiver-init.hex"
    jq --slurpfile upgrade "$probe/receiver-upgrade.json" '.GenericBridge.ReceiverUpgrade=$upgrade[0]' "$approved/manifest.json" > "$approved/updated.json"
    mv "$approved/updated.json" "$approved/manifest.json"
  fi
  "${genesis[@]}" generate --network "$approved" > "$approved/commitments.json"
  mv "$work/source" "$probe/previous-source"
  if ! mv "$approved" "$work/source"; then
    mv "$probe/previous-source" "$work/source"
    exit 1
  fi
fi
go run ./cmd/metis-node genesis inspect code-hashes --network "$work/source" > "$work/code.json"
node tools/da/deploy-local.mjs "$work" "$work/source/manifest.json"
pending=$(mktemp "$work/bridge.json.XXXXXX")
node tools/bridge/deploy-l1.mjs "$work" "$work/source/manifest.json" "$work/code.json" "${2:-bridge}" > "$pending"
jq -e --slurpfile m "$work/source/manifest.json" '.Hub==$m[0].GenericBridge.Hub and .Receiver==$m[0].GenericBridge.Receiver and .l1MetisToken==$m[0].GenericBridge.L1METISToken' "$pending" >/dev/null
jq -e --slurpfile m "$work/source/manifest.json" '.address==$m[0].GenericBridge.Settlement.Proxy.Account and .proxyCodeHash==$m[0].GenericBridge.Settlement.Proxy.CodeHash and .implementationCodeHash==$m[0].GenericBridge.Settlement.Implementation.CodeHash and .instance==$m[0].GenericBridge.SettlementInstance' "$work/route.json" >/dev/null
mv "$pending" "$work/bridge.json"
