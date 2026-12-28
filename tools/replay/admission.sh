#!/usr/bin/env bash
set -euo pipefail

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export METIS_ADMISSION_RESOURCE_DIR="$work"
node tools/run-go-tests.mjs ./node TestAdmissionStateShardResources
cargo nextest run --locked -p metis-execution-stf --test normal --run-ignored=only --no-tests=fail -- --exact admission_state_shard_resources
