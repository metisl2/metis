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
echo "Publication and acceptance evidence in $work"
