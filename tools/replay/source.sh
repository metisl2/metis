#!/usr/bin/env bash
set -euo pipefail

bash tools/replay/archive.sh source
go test -count=1 ./cmd/metis-node ./internal/replay ./tools/devnet/l1-history ./l1source
go test -count=1 ./node -run 'TestRotatedValidatorReference|TestIndependentBidFailure|TestFrozenSourceAttempt|TestSourceInstallRecovery|TestAuthenticatedFinalityHalt'
cargo test --locked -p metis-protocol --lib l1::tests
cargo test --locked -p metis-protocol --test l1
cargo test --locked -p metis-protocol --test consensus publication_history
cargo test --locked -p metis-protocol --test consensus replaceable_finality_evidence
(cd contracts && forge test --match-test testOriginIndexAcrossRepeatedIdentityAndEviction)
