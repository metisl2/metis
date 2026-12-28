#!/usr/bin/env bash
# Recheck the fee-bearing archive and finality openings from settlement-live.sh snapshot.
set -euo pipefail
work=$(cd "${1:?settlement archive required}" && pwd)
run=$(mktemp -d "$work/snapshot.XXXXXX")
node="$run/metis-node"
export METIS_RECOVERY_APPROVAL="$work/recovery-approval.json"
go build -tags metis_dev_recovery -o "$node" ./cmd/metis-node
source tools/devnet/standalone.sh
prepare_standalone_node "$node" "$run/archive" "$work/source" full >/dev/null
accepted=$(jq -er .acceptedID "$work/first.accepted.json")
dir="$work/accepted-finality"
checkpoint=$(jq -er .id "$work/window/settlement-next.json")
result="$run/native.json"
go run ./cmd/metis-da settlement verify-registration --work "$work" --accepted-id "$accepted" --checkpoint-id "$checkpoint" | jq '{verified:.}' > "$result"
version=$(jq -er .HistoryVersion "$dir/$checkpoint.registration.json")
trust=(--route "$work/route.json" --history-version "$version" --accepted-id "$accepted" --checkpoint-id "$checkpoint")
export_args=(snapshot --datadir "$run/archive" export "${trust[@]}" --registration "$dir/$checkpoint.registration.json" --accepted-evidence "$dir/$accepted.$checkpoint.evidence.json")
if "$node" "${export_args[@]}" "$run/incomplete.json" 2>"$run/missing-history.txt"; then
  echo "Snapshot export accepted incomplete local history" >&2
  exit 1
fi
rg -Fxq 'Error: replay snapshot history to H2: restore height 1: pebble: not found' "$run/missing-history.txt"
[[ ! -e "$run/incomplete.json" ]]
go run ./cmd/metis-node replay signed --network "$work/source" --records "$work/history" --datadir "$run/archive" --resume --through 5 --expected-head "$work/head.json" > "$run/reference.json"
"$node" "${export_args[@]}" "$run/snapshot.json"

# Only Published transitions belong in a transferable snapshot. Check a
# missing Source, the wrong parent and read-only supplementation at H1.
cp -R "$work/recovered" "$run/isolated"
prepare_standalone_node "$node" "$run/isolated" "$work/source" full >/dev/null
supplement=(snapshot --datadir "$run/isolated" export "${trust[@]}" --registration "$dir/$checkpoint.registration.json" --accepted-evidence "$dir/$accepted.$checkpoint.evidence.json")
mkdir "$run/wrong-parent"
cp "$work/history/2.history.json" "$run/wrong-parent/1.history.json"
if "$node" "${supplement[@]}" --history "$run/wrong-parent" "$run/wrong.json" 2>"$run/wrong.log"; then
  echo "Snapshot export accepted an unrelated native proof" >&2
  exit 1
fi
rg -Fq 'authenticate snapshot source chain' "$run/wrong.log"
[[ ! -e "$run/wrong.json" ]]
"$node" "${supplement[@]}" --history "$work/history" "$run/supplemented.json"
cmp "$run/snapshot.json" "$run/supplemented.json"
if "$node" "${supplement[@]}" "$run/no-history.json" 2>"$run/no-history.log"; then
  echo "Snapshot export installed the temporary native proof" >&2
  exit 1
fi
rg -Fq 'snapshot missing native History at H1' "$run/no-history.log"
[[ ! -e "$run/no-history.json" ]]
restore=(history restore-source --network "$work/source" --datadir "$run/isolated" --height 1)
if "$node" "${restore[@]}" --history "$run/wrong-parent" 2>"$run/restore-wrong.log"; then
  echo "Source restoration accepted the wrong parent" >&2
  exit 1
fi
"$node" "${restore[@]}" --history "$work/history"
"$node" "${supplement[@]}" "$run/repaired.json"
cmp "$run/snapshot.json" "$run/repaired.json"

jq -n --arg dir "$run/full" --arg network "$work/source" \
  '{Dir:$dir,History:{Mode:"archive"},Network:$network,Listen:"/ip4/127.0.0.1/udp/0/quic-v1"}' > "$run/full.json"
"$node" snapshot import "${trust[@]}" --config "$run/full.json" "$run/snapshot.json"
# Exercise the unadvanced H2 seed before the rotation tests replay it.
bash tools/da/replay-fault-check.sh "$work" next --snapshot-datadir "$run/full"
# The imported snapshot authenticates H2. Its suffix must be recoverable
# with no access to the native history files used for the control run.
(
  mv "$work/history" "$run/native-control"
  trap 'mv "$run/native-control" "$work/history"' EXIT
  bash tools/da/replay-finalized.sh "$work" next "$run/da-recovered" --snapshot-datadir "$run/full" > "$run/da-recovered.json"
)
jq -e --slurpfile next "$work/next.accepted.json" --slurpfile expected "$work/head.json" '
  .TargetAcceptedID==$next[0].acceptedID and .CommonHead==$expected[0] and .VerifiedThrough==$expected[0].H and .Gap==null
' "$run/da-recovered.json" >/dev/null
prepare_standalone_node "$node" "$run/da-recovered" "$work/source" archive > "$run/da-status.json"
jq -e --slurpfile expected "$work/head.json" '.Head==$expected[0] and .Ranges.FirstRecord==3' "$run/da-status.json" >/dev/null

METIS_SNAPSHOT_RUN="$run" node tools/run-go-tests.mjs ./internal/noderun -tags=metis_dev_recovery TestSnapshotNativeSuffix
# Use only the suffix Batch and its authenticated H2 opening for both exports.
go build -tags metis_dev_recovery -o "$run/metis-da" ./cmd/metis-da
cp -R "$run/da-recovered" "$run/suffix"
suffix_inputs() {
  local datadir=$1 output=$2
  shift 2
  "$run/metis-da" inputs export "$(jq -er .ID "$work/next.batch.json")" \
    --network "$work/source" --datadir "$datadir" --archive "$work/archive" --route "$work/route.json" \
    --l1-evidence "$work/publication-evidence-next" --accepted-id "$(jq -er .acceptedID "$work/next.accepted.json")" \
    --blobs "$run/$output.blobs" "$@" > "$run/$output.json"
}
suffix_inputs "$work/producer" control --transitions "$run/control.jsonl"
suffix_inputs "$run/suffix" summary
for ext in json blobs; do cmp "$run/control.$ext" "$run/summary.$ext"; done
for h in 3 5; do
  if suffix_inputs "$run/suffix" fail --transitions "$run/fail.jsonl" 2>"$run/gap-$h.log"; then exit 1; fi
  test ! -e "$run/fail.jsonl"
  test ! -e "$run/fail.blobs"
  if (( h == 3 )); then
    grep -Fq 'missing UPDATE history at H3' "$run/gap-$h.log"
    for link in 3 4; do
      "$node" history restore-source --network "$work/source" --datadir "$run/suffix" --height "$link" --history "$work/history"
    done
  else
    grep -Fq 'transition at H5: penalty candidate' "$run/gap-$h.log"
  fi
done
"$node" history restore-candidate --network "$work/source" --datadir "$run/suffix" --height 5 --records "$work/history"
suffix_inputs "$run/suffix" restored --transitions "$run/restored.jsonl"
for ext in json blobs jsonl; do cmp "$run/control.$ext" "$run/restored.$ext"; done
# Re-export the authenticated snapshot using DA and historical source evidence alone.
bash tools/da/replay-finalized.sh "$work" next "$run/unsigned" --history "$work/history" > "$run/unsigned-archive.json"
prepare_standalone_node "$node" "$run/unsigned" "$work/source" full >/dev/null
"$node" snapshot --datadir "$run/unsigned" export "${trust[@]}" \
  --registration "$dir/$checkpoint.registration.json" --accepted-evidence "$dir/$accepted.$checkpoint.evidence.json" \
  "$run/unsigned-snapshot.json"
cmp "$run/snapshot.json" "$run/unsigned-snapshot.json"

# Start through the public node command before reopening the stores for replay.
"$node" run --ipcdisable --datadir "$run/full" > "$run/full.log" 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true' EXIT
for ((attempt=0;attempt<100;attempt++)); do
  kill -0 "$pid"
  if "$node" status --datadir "$run/full" > "$run/status.json" 2>/dev/null; then break; fi
  sleep 0.1
done
jq -e --slurpfile accepted "$result" '.Retention.Mode=="archive" and .Ranges.CLStateFrom==$accepted[0].verified.H and .Ranges.FirstRecord==0 and .Head.BlockID==$accepted[0].verified.BlockID' "$run/status.json" > /dev/null
kill -TERM "$pid"
wait "$pid"
trap - EXIT
jq -n --slurpfile route "$work/route.json" --arg registered "$checkpoint" --arg accepted "$accepted" --argjson version "$version" '{Route:$route[0],RegisteredID:$registered,HistoryVersion:$version,AcceptedID:$accepted}' > "$run/trust.json"
export METIS_SNAPSHOT_RUN="$run" METIS_GENESIS_SOURCE_DIR="$work/source"
node tools/run-go-tests.mjs ./internal/l1sync -tags=metis_dev_recovery TestDAFinalizedSnapshot
node tools/run-go-tests.mjs ./internal/replay TestSnapshotBatchReplayCursor
node tools/run-go-tests.mjs ./node -race -tags=metis_dev_recovery \
  TestFinalizedSnapshot TestFinalizedSnapshotSignatureRange TestFinalizedStateRotation
node tools/run-go-tests.mjs ./internal/noderun -race -tags=metis_dev_recovery -timeout=20m TestFinalizedAutomaticStateRotation
node tools/run-go-tests.mjs ./p2p TestSnapshotHeaderRange
cp "$work/history/"*.history.json "$work/history/"*.ssz "$work/history/"*.rlp "$work/history/head.json" "$work/source/"*.json "$work/source/execution.l2state" "$run/"
cp "$result" "$run/accepted.json"
go run ./cmd/metis-node genesis inspect records --network "$work/source" > "$run/genesis_state.json"
# Verify the actual State-proof inputs across the two frozen Batch domains.
go run ./cmd/metis-da inputs export "$(jq -er .ID "$work/first.batch.json")" "$(jq -er .ID "$work/next.batch.json")" \
  --route "$work/route.json" --archive "$work/archive" --network "$work/source" --datadir "$run/archive" \
  --transitions "$run/both.jsonl" > "$run/both.json"
cargo nextest run --locked -p metis-execution-stf --test normal --run-ignored=only --no-tests=fail -- --exact exported_snapshot_batches
export METIS_MIXED_HISTORY="$run"
cargo nextest run --locked -p metis-protocol --test consensus --run-ignored=only --no-tests=fail -- --exact finalized_snapshot_interval
cargo nextest run --locked -p metis-execution-stf --lib --run-ignored=only --no-tests=fail -- --exact snapshot::finalized_snapshot_normal
