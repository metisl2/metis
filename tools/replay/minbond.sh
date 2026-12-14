#!/usr/bin/env bash
set -euo pipefail

go test -count=1 -v ./node -run '^Test(MinBondIntervals|PermanentSequencers(NoReveal|InvalidPayload)?)$'
cargo test --release --locked -p metis-native-state
