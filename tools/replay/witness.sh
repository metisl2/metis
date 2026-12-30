#!/usr/bin/env bash
set -euo pipefail

node tools/run-go-tests.mjs ./rpc TestArchivedWitnessRPC \
  --require-subtest=wallet-interval --require-subtest=full-block-interval \
  --require-subtest=state-block-interval
