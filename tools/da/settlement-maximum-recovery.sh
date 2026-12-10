#!/usr/bin/env bash
set -euo pipefail
work=$1
export METIS_SUBMITTER_BIN="$PWD/$work/metis-submitter"
export METIS_REQUEST_HISTORY_EXPORT="$PWD/$work/vectors" METIS_GENESIS_SOURCE_DIR="$PWD/$work/source"
go test -count=1 ./node -run '^TestMaximumRecoveryRecords$'
gzip -dc "$work/vectors/TestMaximumRecoveryRecords.json.gz" > "$work/maximum.json"
for h in {1..6}; do
  jq -er --argjson h "$h" '.Steps[$h-1].Witness | ltrimstr("0x")' "$work/maximum.json" | xxd -r -p > "$work/history/$h.witness.rlp"
  jq -er --argjson h "$h" '.Steps[$h-1].Record | ltrimstr("0x")' "$work/maximum.json" | xxd -r -p > "$work/history/$h.ssz"
done
test "$(wc -c < "$work/history/6.ssz")" -eq 1060149
go run ./cmd/metis-replay files --network "$work/source" --datadir "$work/producer" --history "$work/history" --count 6 > "$work/head.json"
node tools/genesis/register-checkpoint.mjs "$work" settlement-gloas
parent_height=0
while (( parent_height < 5 )); do
  name="parent-$parent_height"
  bash tools/da/prepare-range.sh "$work" "$name" 5 --next
  node tools/da/accept-local.mjs "$work" "$name" gloas
  parent_height=$(jq -er --argjson start "$parent_height" '.height | select(. > $start and . <= 5)' "$work/$name.accepted.json")
done
bash tools/da/prepare-range.sh "$work" maximum 6 --none
jq -e '.Manifest.startHeight==6 and .Manifest.endHeight==6 and (.BlobVersionedHashes|length)==9' "$work/maximum.batch.json" >/dev/null
node tools/da/accept-local.mjs "$work" maximum gloas
slot=$(jq -er '.slot|tonumber' "$work/maximum.accepted.json")
node tools/genesis/register-checkpoint.mjs "$work" settlement-gloas "$((slot+4))"
node tools/da/accepted-evidence.mjs "$work" gloas maximum
METIS_ACCEPTED_ARCHIVE="$PWD/$work" go test -count=1 ./cmd/metis-replay -run '^TestReplayCheckpointAcceptedOutput$'
bash tools/da/replay-finalized.sh "$work" maximum "$work/recovered" > "$work/recovered.json"
jq -e --slurpfile head "$work/head.json" --slurpfile accepted "$work/maximum.accepted.json" '
  .CommonHead==$head[0] and .TargetAcceptedID==$accepted[0].acceptedID and .VerifiedThrough==6 and .Gap==null
' "$work/recovered.json" >/dev/null
node tools/da/pack-settlement-fixture.mjs "$work" maximum-recovery
METIS_RECOVERY_SETTLEMENT="$PWD/$work" cargo test --locked -p metis-execution-stf --test normal maximum_recovery_settlement -- --exact
