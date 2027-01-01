#!/usr/bin/env bash
# Recheck the fee-bearing archive and finality openings from settlement-live.sh snapshot.
set -euo pipefail
work=$(cd "${1:?settlement archive required}" && pwd)
run=$(mktemp -d "$work/snapshot.XXXXXX")
node="$run/metis-node"
go build -o "$node" ./cmd/metis-node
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
rg -Fq 'Error: replay snapshot history to H2: ' "$run/missing-history.txt"
[[ ! -e "$run/incomplete.json" ]]
go run ./cmd/metis-node replay signed --network "$work/source" --records "$work/history" --datadir "$run/archive" --resume --through 5 --expected-head "$work/head.json" > "$run/reference.json"
"$node" "${export_args[@]}" "$run/snapshot.json"
jq -n --arg dir "$run/full" --arg network "$work/source" \
  '{Dir:$dir,History:{Mode:"archive"},Network:$network,Listen:"/ip4/127.0.0.1/udp/0/quic-v1"}' > "$run/full.json"
"$node" snapshot import "${trust[@]}" --config "$run/full.json" "$run/snapshot.json"
# Start unsigned DA recovery at the exact accepted checkpoint.
bash tools/da/replay-finalized.sh "$work" next "$run/da-recovered" --snapshot-datadir "$run/full" > "$run/da-recovered.json"
jq -e --slurpfile expected "$work/head.json"   '.CommonHead==$expected[0] and .VerifiedThrough==$expected[0].H and .Gap==null' "$run/da-recovered.json" >/dev/null
prepare_standalone_node "$node" "$run/da-recovered" "$work/source" archive > "$run/da-status.json"
jq -e --slurpfile expected "$work/head.json" '.Head==$expected[0] and .Ranges.FirstRecord==3' "$run/da-status.json" >/dev/null

# Re-export the authenticated snapshot using DA and historical source evidence alone.
bash tools/da/replay-finalized.sh "$work" next "$run/unsigned" > "$run/unsigned-archive.json"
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
node tools/run-go-tests.mjs ./internal/l1sync TestDAFinalizedSnapshot \
  --require-subtest=publication --require-subtest=finalized
node tools/run-go-tests.mjs ./internal/replay TestSnapshotBatchReplayCursor \
  --require-subtest=finalized_identity
node tools/run-go-tests.mjs ./node -race TestFinalizedSnapshot \
  --require-subtest=finalized_unsigned_continuation \
  --require-subtest={accepted,unregistered_checkpoint,checkpoint_before_acceptance} \
  --require-subtest={ledger,missing_source,storage,code,ancestor} \
  --require-subtest=existing_{signer,genesis,operator.json,keystore,operator.password} \
  --require-subtest={execution,published,installed}
node tools/run-go-tests.mjs ./node -race TestFinalizedSnapshotSignatureRange \
  --require-subtest=preserve_existing_signer --require-subtest=preserve_observed_Open_on_reinstall
node tools/run-go-tests.mjs ./node -race TestFinalizedStateRotation \
  --require-subtest=imported_history \
  --require-subtest={state-prepared,state-published,state-published-tip,finality-replaced}
node tools/run-go-tests.mjs ./internal/noderun -race -timeout=20m TestFinalizedAutomaticStateRotation \
  --require-subtest=LaterSnapshotWithMissingEarlierEvidence \
  --require-subtest=recheck_prepared_target_after_head_advances \
  --require-subtest=Gateway --require-subtest=ImportedSnapshotWithoutEarlierSidecars
node tools/run-go-tests.mjs ./p2p TestSnapshotHeaderRange
cp "$work/history/"*.history.json "$work/history/"*.ssz "$work/history/"*.rlp "$work/history/head.json" "$work/source/"*.json "$work/source/execution.l2state" "$run/"
cp "$result" "$run/accepted.json"
go run ./cmd/metis-node genesis inspect records --network "$work/source" > "$run/genesis_state.json"
# Verify the actual State-proof inputs across the two frozen Batch domains.
go run ./cmd/metis-da inputs export "$(jq -er .ID "$work/first.batch.json")" "$(jq -er .ID "$work/next.batch.json")" \
  --route "$work/route.json" --archive "$work/archive" --network "$work/source" --datadir "$run/archive" \
  --transitions "$run/both.jsonl" --blobs "$run/both.blobs" > "$run/both.json"
# Keep the real Blobs and Manifest commitments intact while varying the private witness.
verify_da(){
  cargo run --quiet --locked -p metis-da-blob --bin verify-da -- "$1" "$run/both.blobs"
}
verify_da "$run/both.json" > "$run/verified.json"
reject_da(){
  local change=$1 reason=$2 batch=${3:-}
  jq "$change" "$run/both.json" > "$run/altered.json"
  if verify_da "$run/altered.json" 2>"$run/rejected.txt"; then
    echo "verify-da accepted $change" >&2
    exit 1
  fi
  if ! rg -q "$reason" "$run/rejected.txt" ||
     { [[ -n "$batch" ]] && ! rg -Fqx "Error: DA verification failed for $batch" "$run/rejected.txt"; }; then
    echo "Unexpected rejection for $change, wanted $reason ${batch:+in $batch}" >&2
    cat "$run/rejected.txt" >&2
    exit 1
  fi
}
first=$(jq -er '.Prepared[0].ID' "$run/both.json")
second=$(jq -er '.Prepared[1].ID' "$run/both.json")
range_error='unexpected range, endpoint, version or commitment'
reject_da 'del(.PublishedOpenings)' 'missing field `PublishedOpenings`'
reject_da '.PublishedOpenings |= .[:1]' "$range_error"
reject_da '.PublishedOpenings += [.PublishedOpenings[1]]' "$range_error"
reject_da '.PublishedOpenings[1] = .PublishedOpenings[0]' 'invalid Published proof' "$second"
# With A at entry, H1 appears to inherit. Preflight reads the Anchor's
# execution number as H2's length. It either exceeds the remaining bytes
# or leaves a zero tag. Changing only the proof reaches the first SMT check.
reject_da '.PublishedOpenings |= reverse' '^[[:space:]]*(unknown compact tag|invalid record extent)$' "$first"
reject_da '.PublishedOpenings[0].Proof = .PublishedOpenings[1].Proof' 'invalid Published proof' "$first"
reject_da '.Prepared[1].Parent.ConsensusRoot = .Parent.ConsensusRoot' 'Batch endpoint differs from replay' "$first"
reject_da '.Post.BlockID = .Parent.BlockID' 'Batch endpoint differs from replay' "$second"
bash tools/nextest.sh run --locked -p metis-execution-stf --test normal --run-ignored=only --no-tests=fail -- --exact exported_snapshot_batches
export METIS_MIXED_HISTORY="$run"
bash tools/nextest.sh run --locked -p metis-protocol --test consensus --run-ignored=only --no-tests=fail -- --exact finalized_snapshot_interval
bash tools/nextest.sh run --locked -p metis-execution-stf --lib --run-ignored=only --no-tests=fail -- --exact snapshot::finalized_snapshot_normal
