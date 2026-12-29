#!/usr/bin/env bash
# Usage: bash tools/replay/candidate-trace.sh PHASE BASELINE OUTPUT
# Write the absolute path of a closed penalty-programs deployment to
# REF/penalty-programs.dir. Only disposable copies are opened. To reproduce
# on one checkout with fresh inputs use the following two invocations.
#   bash tools/replay/candidate-trace.sh baseline "$REF" "$REF"
#   bash tools/replay/candidate-trace.sh final "$REF" "$OUT"
set -euo pipefail
cd "$(dirname "$0")/../.."
phase=$1
baseline=$2
out=$3
if [[ $phase == baseline || $phase == final ]]; then
  test -s "$baseline/penalty-programs.dir"
  test -f "$(cat "$baseline/penalty-programs.dir")/both.json"
fi
unset METIS_REOPEN_FIXTURE METIS_RECOVERY_APPROVAL
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp go.mod "$work/measure.mod"
cp go.sum "$work/measure.sum"
geth=$(go list -mod=readonly -f '{{.Module.Dir}}' github.com/ethereum/go-ethereum/core/types)
cp -R "$geth" "$work/geth"
chmod -R u+w "$work/geth"
go mod edit -modfile="$work/measure.mod" -replace=github.com/ethereum/go-ethereum="$work/geth"
node tools/replay/candidate-overlay.mjs "$work"
export METIS_CANDIDATE_INPUT="$baseline/inputs"
unset METIS_CANDIDATE_FREEZE METIS_CANDIDATE_EVENTS
if [[ $phase == baseline ]]; then
  mkdir -p "$METIS_CANDIDATE_INPUT"
  export METIS_CANDIDATE_FREEZE=1
fi
groups=("$phase")
if [[ $phase == baseline || $phase == final ]]; then
  groups=(wp1 wp2-view wp2 wp3-exec wp3-import wp3-recovery wp3-draft)
fi
if [[ $phase == final ]]; then groups+=(boundaries); fi
flags=(-timeout=45m)
measure() {
  local pkg=$1
  shift
  node tools/run-go-tests.mjs "./$pkg" "${flags[@]}" "$@"
}
prepare_fixture() {
  local source_dir
  source_dir=$(cat "$baseline/penalty-programs.dir")
  export METIS_REOPEN_FIXTURE="$work/$pass-$group"
  mkdir "$METIS_REOPEN_FIXTURE"
  cp -R "$source_dir"/{source,history,both,both.json} "$METIS_REOPEN_FIXTURE/"
  export METIS_RECOVERY_APPROVAL="$METIS_REOPEN_FIXTURE/both.json"
}
for pass in plain observed; do
  if [[ "$pass" == observed ]]; then
    unset METIS_CANDIDATE_FREEZE
    flags+=("-modfile=$work/measure.mod" -mod=readonly "-overlay=$work/overlay.json")
    METIS_CANDIDATE_EVENTS="$work/intervals" go test -count=1 -v "${flags[@]}" -run '^TestReaderInterval$' github.com/ethereum/go-ethereum/candidateprobe
    cp "$work/intervals" "$out/trace/intervals.jsonl"
    export METIS_CANDIDATE_EVENTS="$work/control"
    measure protocol TestCandidateTraceControl
    measure storage TestCandidateSlotControl
    measure node TestCandidateReceiptKeyControl
  fi
  for group in "${groups[@]}"; do
    dir="$out/trace/$group"
    mkdir -p "$dir"
    export METIS_CANDIDATE_OUTPUT="$dir/$pass"
    export METIS_CANDIDATE_REJECTIONS="$dir/$pass-rejections"
    mkdir "$METIS_CANDIDATE_OUTPUT" "$METIS_CANDIDATE_REJECTIONS"
    if [[ "$pass" == observed ]]; then export METIS_CANDIDATE_EVENTS="$dir/events"; fi
    case "$group" in
      wp1) measure protocol TestCandidateProjectionTrace ;;
      wp2-view) measure protocol TestCandidateViewTrace ;;
      wp2) measure storage TestCandidateMaterialTrace ;;
      wp3-exec) measure node TestCandidateExecutionTrace ;;
      wp3-import)
        prepare_fixture
        measure node -tags=metis_dev_recovery TestCandidateImportTrace TestIntervalDecodeScopes TestIntervalKeyReveals TestCandidateRepairTrace
        measure internal/replay -tags=metis_dev_recovery TestSignedPenaltyOverlap
        unset METIS_REOPEN_FIXTURE METIS_RECOVERY_APPROVAL ;;
      wp3-recovery) measure node TestCandidateDeliveryReuse TestCandidateRecoveryPaths TestProductionResultReuse ;;
      wp3-draft) measure node TestCandidateDraftTrace ;;
      boundaries)
        measure node TestCandidateTransport TestPoolSelectionOwnership TestCandidateBidRejection TestSelectedRecordOwnership TestProductionPendingRepresentation TestDeliveryCutoff
        measure storage TestCandidateRevealMaterialTrace
        prepare_fixture
        measure internal/replay -tags=metis_dev_recovery TestSignedPenaltyOverlapWitnessFailure
        unset METIS_REOPEN_FIXTURE METIS_RECOVERY_APPROVAL
        measure internal/noderun TestSignedArchiveMaterial
        ;;
      *) exit 2 ;;
    esac
  done
done
cp "$work/control" "$out/trace/control.jsonl"
for group in "${groups[@]}"; do
  node tools/replay/candidate-check.mjs "$phase" "$group" "$out/trace/$group" "$out/trace/control.jsonl" "$baseline"
done
if [[ $phase == final ]]; then
  node tools/replay/candidate-calibrate.mjs "$out/trace" "$baseline"
fi
