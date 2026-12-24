#!/usr/bin/env bash
# Verify Gloas bootstrap, finalized execution and publication on a new network.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p build
run=$(mktemp -d build/gloas-run.XXXXXX)
export COMPOSE_PROJECT_NAME="metisl2-gloas-$(echo "${run##*.}" | tr '[:upper:]' '[:lower:]')"
trap 'docker compose -p "$COMPOSE_PROJECT_NAME" -f tools/l1/compose.yaml down --volumes' EXIT
export METIS_L1_DATA="$PWD/$run/l1"
bash tools/l1/up.sh
bash tools/l1/capture.sh "$run/l1"
bash tools/l1/source-history.sh "$run/l1" "$run/history"
sources="$run/l1/sources.json"
node tools/genesis/capture.mjs "$run/l1/source/authority.json" \
  "$(jq -er .bn0 "$sources")" "$(jq -er .el0 "$sources")" \
  "$(jq -er .bn1 "$sources")" "$(jq -er .el1 "$sources")" "$run/gloas-evidence.json"
node tools/l1/check-duties.mjs "$run/l1"
