#!/usr/bin/env bash
# Replay the deployed local Settlement and Dispatcher on sibling execution branches.
set -euo pipefail
work=$1
range=$2
el=$(jq -er .el1 "$work/sources.json")
block=$(cast receipt --rpc-url "$el" "$(jq -er .transactionHash "$work/$range.accepted.json")" --json | jq -er .blockNumber)
log="$work/$range-reorg.log"
anvil --host 127.0.0.1 --port 0 --fork-url "$el" --fork-block-number "$((block-1))" --chain-id 754157 --hardfork amsterdam >"$log" 2>&1 &
pid=$!
cleanup(){
  kill "$pid" 2>/dev/null || true
  wait "$pid" || true
  if [[ $range == asset-return ]]; then m7_stop_store; fi
}
trap cleanup EXIT
if [[ $range == asset-return ]]; then
  source tools/executor/static-store.sh
  METIS_BRANCH_CHECK="$(mktemp -d "$work/branch-index.XXXXXX")/check"
  export METIS_BRANCH_CHECK
  go test -c -o "$METIS_BRANCH_CHECK" ./internal/executorrun
fi
until listen=$(sed -n 's/^Listening on //p' "$log") && [[ -n "$listen" ]]; do kill -0 "$pid"; sleep 0.1; done
node tools/bridge/reorg.mjs "$work" "$range" "http://$listen"
