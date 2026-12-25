#!/usr/bin/env bash
# Run a funded local Gloas network and register a finalized checkpoint.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p build
work=$(mktemp -d build/checkpoint.XXXXXX)
export COMPOSE_PROJECT_NAME="metis-checkpoint-$(basename "$work" | tr '[:upper:].' '[:lower:]-')"
trap 'docker compose -p "$COMPOSE_PROJECT_NAME" -f tools/l1/compose.yaml down --volumes' EXIT
generator=${ETHGEN:-.local/bin/ethgen}
if [[ ! -x "$generator" ]]; then
  mkdir -p .local/bin
  GOBIN="$PWD/.local/bin" go install github.com/islishude/eth-genesis-generator/cmd/ethgen@v0.0.3
fi
registrar_prefund=$(node tools/bridge/accounts.mjs registrar-prefund)
deployer_prefund=$(node tools/bridge/accounts.mjs deployer-prefund)
"$generator" init --preset-base minimal --out "$work" --chain-id 754157 --validator-count 64 --fork gloas \
  --execution-contracts system,utils --consensus-param SLOT_DURATION_MS=2000 \
  --prefund "$deployer_prefund" --prefund "$registrar_prefund"
"$generator" generate --config "$work/genesis.yaml" --out "$work/network"
(umask 077; openssl rand -hex 32 > "$work/jwt")
METIS_L1_DATA="$work" bash tools/l1/up.sh
node tools/genesis/register-checkpoint.mjs "$work"
# Only the implementation and proxy use the deployer nonce on this fresh chain.
el=$(jq -er .el0 "$work/sources.json")
test "$(cast balance --rpc-url "$el" --block 0 "${registrar_prefund%=*}")" = 1000000000000000000
test "$(cast balance --rpc-url "$el" --block 0 "${deployer_prefund%=*}")" = 100000000000000000000
test "$(cast nonce --rpc-url "$el" "${deployer_prefund%=*}")" = 2
