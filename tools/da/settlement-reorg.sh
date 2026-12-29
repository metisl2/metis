#!/usr/bin/env bash
# Split the two CL/EL pairs with disjoint validator keys on a funded Gloas genesis.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p build
work=$(mktemp -d build/settlement-reorg.XXXXXX)
export METIS_L1_DATA="$PWD/$work"
export METIS_L1_SOURCES="$PWD/$work/sources.json"
export COMPOSE_PROJECT_NAME="metis-$(basename "$work" | tr '[:upper:].' '[:lower:]-')"
export METIS_PEER_NETWORK="${COMPOSE_PROJECT_NAME}_peers"
compose=(docker compose -f tools/l1/compose.yaml -f tools/da/partition.yaml)
trap 'if [[ $? == 0 ]]; then "${compose[@]}" --profile da down --volumes; else echo "Retained failed gate in $work" >&2; fi' EXIT
generator=${ETHGEN:-.local/bin/ethgen}
if [[ ! -x "$generator" && -z ${ETHGEN:-} ]]; then
  mkdir -p .local/bin
  GOBIN="$PWD/.local/bin" go install github.com/islishude/eth-genesis-generator/cmd/ethgen@v0.0.3
fi
deployer_prefund=$(node tools/bridge/accounts.mjs deployer-prefund)
"$generator" init --preset-base minimal --out "$work" --chain-id 754157 --validator-count 64 --fork gloas \
  --execution-contracts system,utils --consensus-param SLOT_DURATION_MS=3000 \
  --prefund "$deployer_prefund"
"$generator" generate --config "$work/genesis.yaml" --out "$work/network"
(umask 077; openssl rand -hex 32 > "$work/jwt")
prysm_count=16
source tools/l1/start.sh
for bn in "$bn0" "$bn1"; do
  deadline=$((SECONDS+150))
  until curl -fsS "$bn/eth/v1/node/peer_count" | jq -e '.data.connected|tonumber>0' >/dev/null; do
    ((SECONDS<deadline)) || { echo "Beacon peers did not connect before capture" >&2; exit 1; }
    sleep 1
  done
done
bash tools/l1/capture.sh "$work"
node tools/da/deploy-local.mjs "$work"
mkdir "$work/history"
METIS_MIXED_SIGNER_DIR="$PWD/$work/signer" METIS_L1_SOURCES="$PWD/$work/sources.json" METIS_GENESIS_SOURCE_DIR="$PWD/$work/source" METIS_MIXED_HISTORY="$PWD/$work/history" node tools/run-go-tests.mjs ./node TestMixedHistory
go run ./cmd/metis-node replay signed --network "$work/source" --datadir "$work/producer" --records "$work/history" --through 5 > "$work/head.json"
bash tools/da/reorg-range.sh "$work"
