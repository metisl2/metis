#!/usr/bin/env bash
set -euo pipefail

tests=(TestS3LiveDiscovery TestS3LiveRewind TestS3LiveRewindMissingPredecessor)
case "$*" in
  --fixtures) ;;
  "")
    export M7_LOAD=1
    tests+=(TestIncrementalPublication)
    if [[ -n ${METIS_EXECUTOR_ARCHIVE:-} ]]; then tests+=(TestS3LiveRewindRestore); fi
    ;;
  *) echo "Usage: $0 [--fixtures]" >&2; exit 2 ;;
esac

source tools/executor/static-store.sh
trap m7_stop_store EXIT
node tools/run-go-tests.mjs ./executor/publication TestS3ConditionalDiscovery --require-subtest=intervening_append
node tools/run-go-tests.mjs ./executor/publication "${tests[@]}"
