#!/usr/bin/env bash
set -euo pipefail

node tools/run-go-tests.mjs ./rpc TestArchivedWitnessRPC
node tools/run-go-tests.mjs ./rpc TestArchivedSystemIntervals/origin-genesis
node tools/run-go-tests.mjs ./rpc TestArchivedSystemIntervals/origin
bash tools/replay/minbond.sh
bash tools/replay/queue.sh
node tools/run-go-tests.mjs ./node TestFullBlockSystemWork TestFullBlockStateInterval \
  TestMixedIntervalReadOnlyWitness TestBlockEndWitness TestWitnessRPCRetention
cargo test --release --locked -p metis-execution-stf
