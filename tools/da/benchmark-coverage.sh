#!/usr/bin/env bash
# Check Blob publication and development acceptance workloads on Amsterdam.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p build
work=$(mktemp -d "$PWD/build/da-coverage-benchmark.XXXXXX")
forge build --root contracts
anvil --port 0 --hardfork amsterdam --gas-limit 60000000 > "$work/anvil.log" 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null || true; wait "$pid" || true' EXIT
until listen=$(sed -n 's/^Listening on //p' "$work/anvil.log") && [[ -n "$listen" ]]; do
  kill -0 "$pid"
  sleep 0.1
done
mkdir "$work/history"
tar -xzf spec/testvectors/normal-history.tar.gz -C "$work/history"
go run ./tools/da/benchcoverage "http://$listen" merkle contracts/out "$work" | tee "$work/merkle.txt"
# Check the Registry that actually emitted the checkpoint used by the 64-Batch range.
registry=$(jq -er 'select(.registration.status=="0x1" and (.registration.logs|length)==1 and
  (.publications|length)==64 and .acceptance.status=="0x1") | .registration.logs[0].address' "$work/range-64.json")
expected=$(node -p 'require("./tools/l1/preset.mjs").beaconPreset(require("./spec/genesis/authority.json").preset).slotsPerEpoch')
test "$(cast call --rpc-url "http://$listen" "$registry" 'slotsPerEpoch()(uint64)')" = "$expected"
echo "Publication and acceptance evidence in $work"
