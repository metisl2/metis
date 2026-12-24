#!/usr/bin/env bash
# Capture a registered Gloas checkpoint. Exercise a full history window on minimal.
set -euo pipefail
cd "$(dirname "$0")/../../.."
mkdir -p build
work=$(mktemp -d build/beacon-window.XXXXXX)
export METIS_L1_DATA="$PWD/$work" COMPOSE_PROJECT_NAME="metis-window-$(basename "$work" | tr '[:upper:].' '[:lower:]-')"
compose=(docker compose -f tools/l1/window/compose.yaml)
trap '"${compose[@]}" down --volumes' EXIT
generator=${ETHGEN:-.local/bin/ethgen}
if [[ ! -x "$generator" ]]; then
  mkdir -p .local/bin
  GOBIN="$PWD/.local/bin" go install github.com/islishude/eth-genesis-generator/cmd/ethgen@v0.0.3
fi
slot_seconds=2
"$generator" init --preset-base "${L1_PRESET:-minimal}" --out "$work" --chain-id 754157 \
  --validator-count 64 --fork gloas --execution-contracts system,utils \
  --consensus-param "SLOT_DURATION_MS=$((slot_seconds * 1000))" --prefund 0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266=100000000000000000000
"$generator" generate --config "$work/genesis.yaml" --out "$work/network"
(umask 077; openssl rand -hex 32 >"$work/jwt")
source tools/l1/start-prysm.sh
jq -n --arg bn0 "$bn0" --arg bn1 "$bn1" --arg el0 "$el0" --arg el1 "$el1" \
  '$ARGS.named' > "$work/sources.json"
bash tools/l1/capture.sh "$work"
node tools/genesis/register-checkpoint.mjs "$work" capture-window

# The mainnet preset only supplies the short offline registration and
# committee samples. Live window eviction is exercised on minimal.
if [[ $preset == mainnet ]]; then
  curl -fsS "$bn0/eth/v1/beacon/light_client/updates?start_period=0&count=1" |
    jq -e '.[0] | select(.version=="gloas")' > "$work/window/committee.json"
  exit 0
fi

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
