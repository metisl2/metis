#!/usr/bin/env bash
set -euo pipefail

node tools/run-go-tests.mjs ./rpc TestArchivedSystemIntervals/queue
node tools/run-go-tests.mjs ./node TestFullOriginQueueAndMinBond \
  --require-subtest=150 --require-subtest=100
bash tools/nextest.sh run --locked -p metis-execution-stf --lib --no-tests=fail -- --exact queue::maximum_funded_prefix
