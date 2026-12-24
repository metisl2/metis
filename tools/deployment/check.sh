#!/usr/bin/env bash
# Run the deployment failure cases and external governance handoff on a fresh L1.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p build
work=$(mktemp -d build/l1-deployment.XXXXXX)
anvil --port 0 --hardfork amsterdam --gas-limit 60000000 >"$work/anvil.log" 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null || true; wait "$pid" || true' EXIT
until listen=$(sed -n 's/^Listening on //p' "$work/anvil.log") && [[ -n "$listen" ]]; do kill -0 "$pid"; sleep 0.1; done
node tools/deployment/check.mjs "$work" "http://$listen"
