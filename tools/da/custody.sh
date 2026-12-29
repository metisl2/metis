#!/usr/bin/env bash
# Settle H1–100 and H101–200 independently. Only H99 carries INVALID_PAYLOAD.
set -euo pipefail
work=$1
export METIS_DA_BIN="$PWD/$work/metis-da"
go run ./cmd/metis-node replay signed --network "$work/source" --datadir "$work/producer" --records "$work/history" --through 200 > "$work/head.json"
for name in first next; do
  through=100
  if [[ $name == next ]]; then through=200; fi
  bash tools/da/prepare-range.sh "$work" "$name" "$through"
  node tools/genesis/register-checkpoint.mjs "$work" "settlement-$name" --range "$name"
  node tools/da/accept-local.mjs "$work" "$name"
  id=$(jq -er .acceptedID "$work/$name.accepted.json")
  node tools/genesis/register-checkpoint.mjs "$work" consume-accepted "$id"
done
jq -e .checkpoint "$work/window/accepted-$id.json" > "$work/window/settlement-next.json"
node tools/da/accepted-evidence.mjs "$work"
(
  mv "$work/history" "$work/native-control"
  trap 'mv "$work/native-control" "$work/history"' EXIT
  bash tools/da/replay-finalized.sh "$work" next "$work/da-recovered" > "$work/da-recovered.json"
)
jq -e --arg id "$id" --slurpfile head "$work/head.json" '
  .TargetAcceptedID==$id and .CommonHead==$head[0] and .VerifiedThrough==200 and .Gap==null
' "$work/da-recovered.json" >/dev/null

# Replay both Accepted ranges with signed history and private State inputs.
export METIS_CUSTODY_WINDOW="$PWD/$work"
out=$(mktemp -d "$work/custody-stf.XXXXXX")
export METIS_CUSTODY_INPUTS="$PWD/$out"
go run ./cmd/metis-da inputs export "$(jq -er .ID "$work/first.batch.json")" "$(jq -er .ID "$work/next.batch.json")" \
  --route "$work/route.json" --archive "$work/archive" --network "$work/source" --datadir "$work/producer" \
  --transitions "$out/both.jsonl" > "$out/both.json"
cargo nextest run --locked -p metis-execution-stf --test normal --run-ignored=only --no-tests=fail -- --exact custody_batches

node tools/run-go-tests.mjs ./internal/recoveryarchive -tags=metis_dev_recovery -timeout=20m TestCrossAcceptedComparison
node tools/run-go-tests.mjs ./internal/dabuilder -tags=metis_dev_recovery TestInvalidCandidateExport
node tools/run-go-tests.mjs ./internal/noderun -tags=metis_dev_recovery -timeout=45m TestInvalidCandidateReleaseWindow TestInvalidCandidateNativeWitness
