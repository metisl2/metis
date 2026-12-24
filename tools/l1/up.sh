#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
if (( $# )) || [[ ${L1_PRESET:-minimal} != minimal ]]; then
  echo 'usage: METIS_L1_DATA=DIR bash tools/l1/up.sh (minimal only)' >&2
  exit 2
fi
work=${METIS_L1_DATA:-build/l1}
compose=(docker compose -f tools/l1/compose.yaml)
ethgen_version=v0.0.3
mkdir -p "$(dirname "$work")"
export METIS_L1_DATA
METIS_L1_DATA=$(cd "$(dirname "$work")" && pwd)/$(basename "$work")
if [[ ! -e "$work/network/consensus/genesis.ssz" ]]; then
  mkdir -p build
  stage=$(mktemp -d build/l1-init.XXXXXX)
  trap 'rm -rf "$stage"' EXIT
  generator=${ETHGEN:-"$PWD/.local/bin/ethgen"}
  if [[ ! -x "$generator" && -z "${ETHGEN:-}" ]]; then
    mkdir -p "${generator%/*}"
    GOBIN="${generator%/*}" go install "github.com/islishude/eth-genesis-generator/cmd/ethgen@$ethgen_version"
  fi
  "$generator" init --preset-base minimal --out "$stage" --chain-id 754157 --validator-count 128 \
    --fork gloas --execution-contracts system,utils --consensus-param SLOT_DURATION_MS=3000
  "$generator" generate --config "$stage/genesis.yaml" --out "$stage/network"
  (umask 077; openssl rand -hex 32 > "$stage/jwt")
  [[ ! -e "$work" ]] || { echo "Incomplete $work; move it aside before creating a new chain." >&2; exit 1; }
  mv "$stage" "$work"
fi
source tools/l1/start.sh
echo "L1 endpoints written to $work/sources.json"
