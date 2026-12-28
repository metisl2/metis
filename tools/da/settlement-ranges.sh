#!/usr/bin/env bash
set -euo pipefail
work=$1
export METIS_DA_BIN="$PWD/$work/metis-da"
export METIS_CHECK_ARCHIVE_GATE=1
route="$work/route.json"
if [[ ${2:-} == history-programs || ${2:-} == penalty-programs ]]; then
  node tools/da/history-programs.mjs "$work" install
  export METIS_RECOVERY_APPROVAL="$PWD/$work/history-approval.json"
fi
for name in first next; do
  through=2
  if [[ ${2:-} == penalty-programs ]]; then through=3; fi
  if [[ "$name" == next ]]; then through=5; fi
  if [[ ${2:-} != snapshot || $name == first ]]; then
    bash tools/da/prepare-range.sh "$work" "$name" "$through"
  fi
  if [[ ${2:-} == snapshot && $name == first ]]; then
    # Publish the successor before its parent is accepted.
    bash tools/da/prepare-range.sh "$work" next 5
  fi
  node tools/genesis/register-checkpoint.mjs "$work" "settlement-$name" --range "$name"
  if [[ "$name" == first ]]; then
    payer=$(jq -er .registrar "$route")
    el=$(jq -er .el0 "$work/sources.json")
    nonce=$(cast nonce "$payer" --rpc-url "$el")
    node tools/genesis/register-checkpoint.mjs "$work" settlement-first --range first
    jq '.Facts[0].ExecutionHash = .Prepared[0].ID' "$work/first.inputs.json" > "$work/conflicting-facts.inputs.json"
    if node tools/genesis/register-checkpoint.mjs "$work" settlement-first --range conflicting-facts >"$work/conflicting-facts.log" 2>&1; then exit 1; fi
    grep -q 'frozen range history facts changed' "$work/conflicting-facts.log"
    test "$(cast nonce "$payer" --rpc-url "$el")" = "$nonce"
  fi
  if [[ ${2:-} == safe && $name == next ]]; then
    source tools/da/archive-fixture.sh "$work"
  fi
  if [[ ( ${2:-} == history-programs || ${2:-} == penalty-programs ) && $name == first ]]; then
    node tools/da/accept-local.mjs "$work" first --proof-config-hash "$(jq -er .NativeProofConfigHash "$METIS_RECOVERY_APPROVAL")"
    node tools/da/history-programs.mjs "$work" retire
  else
    node tools/da/accept-local.mjs "$work" "$name"
  fi
  if [[ $name == first && -z ${2:-} ]]; then
    # Simulate interruption after inclusion but before the local receipt was saved.
    cp "$work/window/settlement-first.json" "$work/first.checkpoint.json"
    node tools/da/check-local-resume.mjs "$work" first
  fi
  if [[ ${2:-} == snapshot && $name == first ]]; then
    block=$(cast receipt "$(jq -er .transactionHash "$work/first.accepted.json")" blockNumber --rpc-url "$el")
    jq -e --argjson block "$block" '(.carriers|length)>0 and all(.carriers[]; .blockNumber < $block)' "$work/next.publication.json" >/dev/null
    node tools/genesis/register-checkpoint.mjs "$work" consume-accepted "$(jq -er .acceptedID "$work/first.accepted.json")"
    METIS_DA_PREFIX="$PWD/$work" node tools/run-go-tests.mjs ./internal/noderun TestDAFinalizedColdPrefix
    node tools/da/check-finalized.mjs "$work" prefix
    jq -e '.restart.Result.Finalized.H==2 and .restart.Result.daFinalized.H==5' "$work/da-prefix.json" >/dev/null
  fi
done
if [[ ${2:-} == safe ]]; then
  (export METIS_SAFE_REPLAY_RUN="$PWD/$work"
   cd cmd/metis-node
   safe_check=(node ../../tools/run-go-tests.mjs TestSafeDAReplayOnEthereum --)
   "${safe_check[@]}" "$METIS_SAFE_REPLAY_RUN/safe.test"
   METIS_UNAPPROVED_SAFE=1 "${safe_check[@]}" "$METIS_SAFE_REPLAY_RUN/unapproved.test")
fi
accepted=$(jq -er .acceptedID "$work/next.accepted.json")
node tools/genesis/register-checkpoint.mjs "$work" consume-accepted "$accepted"
for name in first next; do
  id=$(jq -er .acceptedID "$work/$name.accepted.json")
  node tools/genesis/register-checkpoint.mjs "$work" consume-accepted "$id"
  jq -e --arg id "$id" '.acceptedID==$id and .checkpoint.id!=null and .completed.checkpoint==.checkpoint.id and .completed.height==.height' "$work/window/accepted-$id.json" >/dev/null
done
jq -e .checkpoint "$work/window/accepted-$accepted.json" > "$work/window/settlement-next.json"
registrar=$(jq -er .registrar "$route")
el=$(jq -er .el0 "$work/sources.json")
nonce=$(cast nonce "$registrar" --rpc-url "$el")
node tools/genesis/register-checkpoint.mjs "$work" consume-accepted "$accepted"
test "$(cast nonce "$registrar" --rpc-url "$el")" = "$nonce"
node tools/da/accepted-evidence.mjs "$work"
if [[ ${2:-} == penalty-programs ]]; then
  bash tools/da/penalty-programs.sh "$work"
  exit
fi
if [[ ${2:-} == history-programs ]]; then
  bash tools/da/replay-finalized.sh "$work" next "$work/recovered" --history "$work/history" > "$work/recovered.json"
  jq -e --arg id "$accepted" --slurpfile expected "$work/head.json" '.TargetAcceptedID==$id and .CommonHead==$expected[0] and .VerifiedThrough==5 and .Gap==null' "$work/recovered.json" >/dev/null
  METIS_HISTORY_PROGRAMS="$PWD/$work" go test -tags metis_dev_recovery -v -count=1 ./internal/noderun -run '^TestHistoricalProgramRetention$'
  exit
fi
# No native replay files exist at the recovery input path during these runs.
mv "$work/history" "$work/native-control"
trap 'mv "$work/native-control" "$work/history"' EXIT
bash tools/da/replay-finalized.sh "$work" next "$work/recovered" > "$work/recovered.json"
jq -e --arg id "$accepted" --slurpfile expected "$work/head.json" '.TargetAcceptedID==$id and .CommonHead==$expected[0] and .VerifiedThrough==5 and .Gap==null' "$work/recovered.json" >/dev/null
if [[ ${2:-} == safe ]]; then
  "$work/metis-node" replay finalized --network "$work/source" --route "$work/route.json" \
    --l1-evidence "$work/publication-evidence-next" --l1-references "$work/sources.json" \
    --accepted-id "$accepted" --through 5 \
    --datadir "$work/recovered-from-beacon" > "$work/recovered-from-beacon.json"
  jq -e --slurpfile archive "$work/recovered.json" '. == $archive[0]' "$work/recovered-from-beacon.json" >/dev/null
fi
mv "$work/native-control" "$work/history"
trap - EXIT
METIS_GENESIS_SOURCE_DIR="$PWD/$work/source" METIS_RECOVERED_SETTLEMENT="$PWD/$work" \
  node tools/run-go-tests.mjs ./rpc -tags=metis_dev_recovery TestRecoveredSettlementRPC
METIS_ACCEPTED_ARCHIVE="$PWD/$work" node tools/run-go-tests.mjs ./l1source/checkpoint TestAcceptedEvidenceIdentity

node tools/genesis/register-checkpoint.mjs "$work" audit
checkpoint=$(jq -er .checkpoint "$work/first.accepted.json")
inclusion=$(jq -er 'select(.finalized.blockHash != null) | .inclusion.transactionHash' "$work"/window/inclusion-*-"$checkpoint".json)
payer=$(jq -er .registrar "$route")
el=$(jq -er .el0 "$work/sources.json")
sender=$(cast rpc eth_getTransactionByHash "$inclusion" --rpc-url "$el" | jq -er .from)
test "$(cast to-check-sum-address "$sender")" = "$payer"
jq -e '.pending==[] and .alerts==[] and .nonce>=2' "$work/window/registration-status.json" >/dev/null

checks=(TestFinalizedArchiveMaintenance)
if [[ ${2:-} == safe ]]; then checks+=(TestInvalidCandidateRelease); fi
if [[ ${2:-} == safe || ${2:-} == snapshot ]]; then
  METIS_SETTLED_ANCHORS="$PWD/$work" METIS_RETENTION_FIXTURE="$PWD/$work" \
    node tools/run-go-tests.mjs ./node -tags=metis_dev_recovery TestSettledAnchorCarriers TestBoundOfflineSignaturePrune
  checks+=(
    TestRecoveredPublicationPrefix TestRecoveredSigningHistory TestOfflineReplayNeedsFinality
    TestRecoveredInheritEndpoint TestRecoveredHistoryBoundary TestRecoveredFinalityHalt
    TestRecoveredFinalitySuffix TestArchiveFinalityHalt TestValidatorArchiveSignedConflict
  )
fi
if [[ ${2:-} == snapshot ]]; then
  checks+=(
    TestFinalizedHistoryLifecycle TestValidatorHistoryWitness TestNativeOnlyHistoryWitness
    TestHistoryAuditPreservesEvidence TestTentativeFinalityConflict TestTentativeCandidateConflict
  )
  METIS_ACCEPTED_ARCHIVE="$PWD/$work" node tools/run-go-tests.mjs ./cmd/metis-da TestReplayCheckpointAcceptedOutput
  METIS_RETENTION_FIXTURE="$PWD/$work" node tools/run-go-tests.mjs ./node -tags=metis_dev_recovery -timeout=20m TestHistoryPruneCrash
fi
METIS_RETENTION_FIXTURE="$PWD/$work" node tools/run-go-tests.mjs ./internal/noderun -tags=metis_dev_recovery -timeout=30m "${checks[@]}"
METIS_SETTLEMENT_GAP="$PWD/$work" node tools/run-go-tests.mjs ./internal/noderun TestSettlementWithoutBlobAccess
if [[ -z ${2:-} || ${2:-} == safe ]]; then
  node tools/da/export-accepted-range.mjs "$work"
  # A valid prefix can change the stream while preserving the receipt and all padding.
  altered=$(mktemp -d "$work/altered-export.XXXXXX")
  ln -s "$PWD/$work"/{head.json,route.json,recovered.json,publication-evidence-next,source} \
    "$PWD/$work"/{first,next}.{inputs,accepted}.json "$PWD/$work/next.blobs" "$altered/"
  node -e '
    const fs = require("node:fs");
    const blob = fs.readFileSync(process.argv[1]);
    blob[0] ^= 1;
    fs.writeFileSync(process.argv[2], blob);
  ' "$work/first.blobs" "$altered/first.blobs"
  if node tools/da/export-accepted-range.mjs "$altered" >"$altered/rejection.log" 2>&1; then exit 1; fi
  grep -q 'Blob KZG commitment differs from versioned hash' "$altered/rejection.log"
  test ! -e "$altered/accepted-range.json"
fi
if [[ ${2:-} == snapshot ]]; then
  # A snapshot starting at H2 needs two later Accepted endpoints and live
  # successors outside both retention windows.
  METIS_ROTATION_SOURCE="$PWD/$work" node tools/run-go-tests.mjs ./internal/noderun TestProduceRotationTail
  bash tools/da/prepare-range.sh "$work" rotation 6
  node tools/genesis/register-checkpoint.mjs "$work" settlement-rotation --range rotation
  node tools/da/accept-local.mjs "$work" rotation
  rotation=$(jq -er '.acceptedID | select(. != null)' "$work/rotation.accepted.json")
  node tools/genesis/register-checkpoint.mjs "$work" consume-accepted "$rotation"
  node tools/da/accepted-evidence.mjs "$work" accepted-demand "$rotation"
  bash tools/da/replay-finalized.sh "$work" rotation "$work/recovered-rotation" > "$work/recovered-rotation.json"
  jq -e --slurpfile inputs "$work/rotation.inputs.json" '.CommonHead == $inputs[0].Post and .VerifiedThrough==6 and .Gap==null' "$work/recovered-rotation.json" >/dev/null
fi
