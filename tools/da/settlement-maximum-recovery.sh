#!/usr/bin/env bash
set -euo pipefail
work=$1
export METIS_DA_BIN="$PWD/$work/metis-da"
export METIS_REQUEST_HISTORY_EXPORT="$PWD/$work/vectors" METIS_GENESIS_SOURCE_DIR="$PWD/$work/source"
node tools/run-go-tests.mjs ./node TestMaximumRecoveryRecords
cp "$work/vectors/TestMaximumRecoveryRecords.json" "$work/maximum.json"
for h in {1..6}; do
  jq -er --argjson h "$h" '.Steps[$h-1].Witness | ltrimstr("0x")' "$work/maximum.json" | xxd -r -p > "$work/history/$h.witness.rlp"
  jq -er --argjson h "$h" '.Steps[$h-1].Record | ltrimstr("0x")' "$work/maximum.json" | xxd -r -p > "$work/history/$h.ssz"
done
test "$(wc -c < "$work/history/6.ssz")" -eq 1059954
go run ./cmd/metis-node replay signed --network "$work/source" --datadir "$work/producer" --records "$work/history" --through 6 > "$work/head.json"
node tools/genesis/register-checkpoint.mjs "$work" settlement-next
parent_height=0
while (( parent_height < 5 )); do
  name="parent-$parent_height"
  bash tools/da/prepare-range.sh "$work" "$name" 5 --next
  node tools/da/accept-local.mjs "$work" "$name" next
  parent_height=$(jq -er --argjson start "$parent_height" '.height | select(. > $start and . <= 5)' "$work/$name.accepted.json")
done
bash tools/da/prepare-range.sh "$work" maximum 6 --none
jq -e '.Manifest.startHeight==6 and .Manifest.endHeight==6 and (.BlobVersionedHashes|length)==9' "$work/maximum.batch.json" >/dev/null
node tools/da/accept-local.mjs "$work" maximum next
slot=$(jq -er '.slot|tonumber' "$work/maximum.accepted.json")
node tools/genesis/register-checkpoint.mjs "$work" settlement-next "$((slot+4))"
node tools/da/accepted-evidence.mjs "$work" next maximum
METIS_ACCEPTED_ARCHIVE="$PWD/$work" node tools/run-go-tests.mjs ./cmd/metis-da TestReplayCheckpointAcceptedOutput
bash tools/da/replay-finalized.sh "$work" maximum "$work/recovered" > "$work/recovered.json"
jq -e --slurpfile head "$work/head.json" --slurpfile accepted "$work/maximum.accepted.json" '
  .CommonHead==$head[0] and .TargetAcceptedID==$accepted[0].acceptedID and .VerifiedThrough==6 and .Gap==null
' "$work/recovered.json" >/dev/null
node tools/da/pack-settlement-fixture.mjs "$work" maximum-recovery
METIS_RECOVERY_SETTLEMENT="$PWD/$work" bash tools/nextest.sh run --locked -p metis-execution-stf --test normal --no-tests=fail -- --exact maximum_recovery_settlement
