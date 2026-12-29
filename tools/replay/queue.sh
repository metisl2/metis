#!/usr/bin/env bash
set -euo pipefail

node tools/run-go-tests.mjs ./rpc TestArchivedSystemIntervals/queue
node tools/run-go-tests.mjs ./node TestFullOriginQueueAndMinBond
cargo nextest run --locked -p metis-execution-stf --lib --no-tests=fail -- --exact queue::maximum_funded_prefix
