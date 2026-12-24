#!/usr/bin/env bash
# Split the two CL/EL pairs with disjoint validator keys on a funded Gloas genesis.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p build
work=$(mktemp -d build/settlement-reorg.XXXXXX)
export METIS_L1_DATA="$PWD/$work"
export METIS_L1_SOURCES="$PWD/$work/sources.json"
export COMPOSE_PROJECT_NAME="metis-$(basename "$work" | tr '[:upper:].' '[:lower:]-')"
export METIS_REFERENCE_STATE_SCHEME=hash METIS_REFERENCE_GCMODE=archive
export METIS_PEER_NETWORK="${COMPOSE_PROJECT_NAME}_peers"
compose=(docker compose -f tools/l1/compose.yaml -f tools/da/partition.yaml)
trap 'if [[ $? == 0 ]]; then "${compose[@]}" --profile da down --volumes; else echo "Retained failed gate in $work" >&2; fi' EXIT
generator=${ETHGEN:-.local/bin/ethgen}
if [[ ! -x "$generator" && -z ${ETHGEN:-} ]]; then
  mkdir -p .local/bin
  GOBIN="$PWD/.local/bin" go install github.com/islishude/eth-genesis-generator/cmd/ethgen@v0.0.3
fi
"$generator" init --preset-base "${L1_PRESET:-minimal}" --out "$work" --chain-id 754157 --validator-count 64 --fork gloas \
  --execution-contracts system,utils --consensus-param SLOT_DURATION_MS=3000 \
  --prefund 0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266=100000000000000000000
"$generator" generate --config "$work/genesis.yaml" --out "$work/network"
(umask 077; openssl rand -hex 32 > "$work/jwt"; openssl rand -hex 32 > "$work/wallet-password.txt")
source tools/l1/prysm-preset.sh
keys="$work/network/validators/keystores"
mkdir "$work/minority" "$work/majority"
files=("$keys"/keystore-*.json)
[[ ${#files[@]} -eq 64 ]]
cp "${files[@]:0:16}" "$work/minority/"
cp "${files[@]:16}" "$work/majority/"
for pair in minority:wallet majority:wallet-right; do
  "${compose[@]}" run --rm --no-deps validator accounts import --accept-terms-of-use \
    --wallet-dir="/work/${pair#*:}" --wallet-password-file=/work/wallet-password.txt \
    --keys-dir="/work/${pair%:*}" --account-password-file=/work/network/validators/keystores/password.txt
done
touch "$work/wallet-imported"
source tools/l1/start-prysm.sh
"${compose[@]}" up -d validator-right
enode=$("${compose[@]}" exec -T el0 geth attach --exec admin.nodeInfo.enode /work/el0/geth.ipc | jq -er .)
link_el(){ "${compose[@]}" exec -T el1 geth attach --exec "admin.addPeer(\"${enode%@*}@el0:30303\")" /work/el1/geth.ipc | jq -e '.==true' >/dev/null; }
link_el
jq -n --arg bn0 "$bn0" --arg bn1 "$bn1" --arg el0 "$el0" --arg el1 "$el1" '{bn0:$bn0,bn1:$bn1,el0:$el0,el1:$el1}' > "$work/sources.json"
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
METIS_MIXED_SIGNER_DIR="$PWD/$work/signer" METIS_L1_SOURCES="$PWD/$work/sources.json" METIS_GENESIS_SOURCE_DIR="$PWD/$work/source" METIS_MIXED_HISTORY="$PWD/$work/history" go test -count=1 -run '^TestMixedHistory$' ./node
go run ./cmd/metis-node replay signed --network "$work/source" --datadir "$work/producer" --records "$work/history" --through 5 > "$work/head.json"
bash tools/da/reorg-range.sh "$work"
