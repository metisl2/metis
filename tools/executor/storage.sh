#!/usr/bin/env bash
set -euo pipefail

source tools/executor/static-store.sh
trap m7_stop_store EXIT
tests=(TestS3ConditionalDiscovery TestIncrementalPublication TestS3LiveDiscovery
  TestS3LiveRewind TestS3LiveRewindMissingPredecessor)
if [[ -n ${METIS_EXECUTOR_ARCHIVE:-} ]]; then tests+=(TestS3LiveRewindRestore); fi
M7_LOAD=1 node tools/run-go-tests.mjs ./executor/publication "${tests[@]}"
