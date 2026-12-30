#!/usr/bin/env bash
set -euo pipefail

bash tools/replay/archive.sh source
go test -count=1 ./cmd/metis-node ./internal/replay ./tools/devnet/l1-history ./l1source
node tools/run-go-tests.mjs ./node TestRotatedValidatorReference TestIndependentBidFailure \
  TestFrozenSourceAttempt TestAuthenticatedFinalityHalt
bash tools/replay/source-install.sh
bash tools/nextest.sh run --locked -p metis-protocol --lib --no-tests=fail -E 'test(/^l1::tests::/)'
cargo test --locked -p metis-protocol --test l1
bash tools/replay/publication.sh
(cd contracts && forge test --match-test testOriginIndexAcrossRepeatedIdentityAndEviction)
