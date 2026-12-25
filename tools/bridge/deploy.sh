#!/usr/bin/env bash
# Freeze the mutually referenced L1 routes and the L2 Genesis before funding a live local bridge.
set -euo pipefail
work=$1
if ! jq -e '.GenericBridge.Settlement.Account and .GenericBridge.Hub.Account' "$work/source/manifest.json" >/dev/null; then
  probe=$(mktemp -d "$work/deploy.XXXXXX")
  mkdir "$probe/source"
  cp "$work/source/"{manifest.json,authority.json,evidence.json,commitments.json,execution.l2state} "$probe/source/"
  el=$(jq -er .el0 "$work/sources.json")
  anvil --host 127.0.0.1 --port 0 --fork-url "$el" --chain-id 754157 --hardfork amsterdam >"$probe/fork.log" 2>&1 &
  fork_pid=$!
  trap 'kill "$fork_pid" 2>/dev/null || true; wait "$fork_pid" || true' EXIT
  until listen=$(sed -n 's/^Listening on //p' "$probe/fork.log") && [[ -n "$listen" ]]; do kill -0 "$fork_pid"; sleep 0.1; done
  jq --arg url "http://$listen" '.el0=$url|.el1=$url' "$work/sources.json" > "$probe/sources.json"
  genesis=(go run ./cmd/metis-node genesis)
  # The bridge deployment is a new development instance built from the same L1 evidence.
  go run ./tools/devnet/command manifest --network "$work/l2-bridge-genesis" --template "$work/source/manifest.json"

  # The disabled L2 runtime hashes live in initializer storage and do not change L1 bytecode.
  "${genesis[@]}" inspect code-hashes --network "$probe/source" > "$probe/core-code.json"
  jq --arg kind "${2:-bridge}" '.LiquidGwei -= (600000000 - .ReserveGwei) | .ReserveGwei=600000000 | .GenericBridge={L1ChainID:754157,RegistryOwner:.LiquidRecipient,OutboxOwner:.LiquidRecipient,DispatcherOwner:.LiquidRecipient,L1BridgeVersion:1,L2BridgeVersion:1,L1OutboxInstanceID:"0x0000000000000000000000000000000000000000000000000000000000000001",L2OutboxInstanceID:"0x0000000000000000000000000000000000000000000000000000000000000002",EpochCapacity:(if $kind=="eth" or $kind=="metis" or $kind=="devnet" then 1 elif $kind=="bridge" then 3 else 2 end),MaxTargetGas:160000,MaxDataBytes:4096,FixedFeeWei:13}' "$work/l2-bridge-genesis/manifest.json" > "$probe/candidate-manifest.json"
  node tools/da/deploy-local.mjs "$probe" "$probe/candidate-manifest.json"
  node tools/bridge/deploy-l1.mjs "$probe" "$probe/candidate-manifest.json" "$probe/core-code.json" "${2:-bridge}" > "$probe/bridge.json"
  approved="$probe/approved"
  mkdir "$approved"
  cp "$work/source/"{authority,evidence}.json "$approved/"
  jq --slurpfile settlement "$probe/settlement-deployment/plan.json" --slurpfile bridge "$probe/bridge-deployment/plan.json" \
    '.GenericBridge += ($settlement[0].genesisBindings + $bridge[0].genesisBindings)' "$probe/candidate-manifest.json" > "$approved/manifest.json"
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
jq -e --slurpfile m "$work/source/manifest.json" '
  $m[0].GenericBridge as $b |
  .Registry == $b.Registry and .Hub == $b.Hub and .Escrow == $b.Escrow and .Receiver == $b.Receiver and
  .l1MetisToken == $b.L1METISToken
' "$pending" >/dev/null
jq -e --slurpfile m "$work/source/manifest.json" '
  $m[0].GenericBridge as $b |
  .network == $m[0].Instance and .address == $b.Settlement.Account and
  .proxyCodeHash == $b.Settlement.CodeHash and .instance == $b.SettlementInstance and
  .registry == $b.HistoryRegistry.Account and .registryCodeHash == $b.HistoryRegistry.CodeHash and
  .historyInstance == $b.HistoryInstance and .historyVersion == $b.HistoryVersion
' "$work/route.json" >/dev/null
if [[ ${2:-bridge} == asset ]]; then
  # Audit the initial implementation under its deployment block, before any governed upgrades.
  hub=$(jq -er .l1Hub "$pending")
  endpoint=$(jq -er .el1 "$work/sources.json")
  deployed=$(jq -er .contracts.Hub.blockNumber "$work/bridge-deployment/addresses.json")
  implementation=$(cast implementation --rpc-url "$endpoint" --block "$deployed" "$hub")
  expected=$(jq -er .contracts.HubImplementation.address "$work/bridge-deployment/plan.json")
  [[ $(cast to-check-sum-address "$expected") == $(cast to-check-sum-address "$implementation") ]]
fi
mv "$pending" "$work/bridge.json"
