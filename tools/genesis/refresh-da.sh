#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/../.."
vectors="$PWD/spec/testvectors/da"

METIS_BLOB_PAIR_SOURCE="$vectors/pair/source.ssz.gz" go test -count=1 ./node -run '^TestTwoBlobFixtureHistory$'
METIS_RANGE_OUTPUT="$vectors" METIS_BLOB_PAIR_INPUT="$vectors/pair" METIS_BLOB_INPUT="$vectors/segment" \
  go test -count=1 ./da -run '^Test(TwoBlobRecovery|SegmentBlob|ProvenReplayExpandedBudget|CurrentReplayRange)$'
METIS_EXPORT_BACKLOG_VECTOR=1 go test -count=1 ./internal/dabuilder -run '^TestBacklogSettlementVector$'
METIS_EXPORT_SIGNATURE_VECTOR=1 go test -count=1 ./protocol -run '^TestSignaturePublicValues$'
