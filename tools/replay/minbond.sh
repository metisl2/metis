#!/usr/bin/env bash
set -euo pipefail

node tools/run-go-tests.mjs ./node TestMinBondIntervals TestPermanentSequencers \
  TestPermanentSequencersNoReveal TestPermanentSequencersInvalidPayload
cargo test --release --locked -p metis-native-state
