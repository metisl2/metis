#!/usr/bin/env bash
# Capture a registered Gloas checkpoint. Exercise a full history window on minimal.
set -euo pipefail
cd "$(dirname "$0")/../../.."
mkdir -p build
work=$(mktemp -d build/beacon-window.XXXXXX)
export METIS_L1_DATA="$PWD/$work" COMPOSE_PROJECT_NAME="metis-window-$(basename "$work" | tr '[:upper:].' '[:lower:]-')"
compose=(docker compose -f tools/l1/compose.yaml)
trap '"${compose[@]}" down --volumes' EXIT
generator=${ETHGEN:-.local/bin/ethgen}
if [[ ! -x "$generator" ]]; then
  mkdir -p .local/bin
  GOBIN="$PWD/.local/bin" go install github.com/islishude/eth-genesis-generator/cmd/ethgen@v0.0.3
fi
slot_seconds=2
registrar_prefund=$(node tools/bridge/accounts.mjs registrar-prefund)
deployer_prefund=$(node tools/bridge/accounts.mjs deployer-prefund)
"$generator" init --preset-base minimal --out "$work" --chain-id 754157 \
  --validator-count 64 --fork gloas --execution-contracts system,utils \
  --consensus-param "SLOT_DURATION_MS=$((slot_seconds * 1000))" --prefund "$deployer_prefund" --prefund "$registrar_prefund"
"$generator" generate --config "$work/genesis.yaml" --out "$work/network"
(umask 077; openssl rand -hex 32 >"$work/jwt")
source tools/l1/start.sh
bash tools/l1/capture.sh "$work"
node tools/genesis/register-checkpoint.mjs "$work" capture-window

# Wait for the target to leave block_roots before requesting its historical opening.
target=$(jq -er .target "$work/window/baseline.json")
window=$(curl -fsS "$bn1/eth/v1/config/spec" | jq -er '.data.SLOTS_PER_HISTORICAL_ROOT|tonumber')
last=$((target + window))
deadline=$((SECONDS + window * slot_seconds + 900))
until curl -fsS --max-time 5 "$bn1/eth/v1/beacon/headers/finalized" | jq -e --argjson last "$last" \
    '(.data.header.message.slot | tonumber) > $last and .finalized and (.execution_optimistic == false)' >/dev/null; do
  (( SECONDS < deadline )) || { echo "Historical window did not finalize" >&2; exit 1; }
  sleep 12
done
node tools/genesis/register-checkpoint.mjs "$work" recover-window

# Authenticate the later committee from the original Gloas bootstrap on this same chain.
node tools/genesis/capture.mjs "$work/source/authority.json" "$bn0" "$el0" "$bn1" "$el1" "$work/window/finality.json" "$work/window/reference.json"
jq -e '.updates | length > 0' "$work/window/finality.json" >/dev/null
