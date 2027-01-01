#!/usr/bin/env bash
# Run from the repository root with compiled contract artifacts.
set -euo pipefail

node tools/run-go-tests.mjs ./cmd/metis-node -race TestFinalizedPipeCLI \
  --require-subtest={normal,closed_reader}
node tools/run-go-tests.mjs ./internal/replay -race TestReplayStageRestart \
  --require-subtest={clean,halt,rename}
node tools/run-go-tests.mjs ./internal/replay -race TestReplayConflictTransfer \
  --require-subtest={retry,observer}
node tools/run-go-tests.mjs ./cmd/metis-node -race TestSignedResumeHistoryCLI \
  --require-subtest={default_overlap,default_advance,separate_overlap,separate_advance,valid_default,valid_separate}
node tools/run-go-tests.mjs ./internal/replay -race TestSignedResumeHistory \
  --require-subtest={records,batch}/{1,2}.history.json
node tools/run-go-tests.mjs ./internal/replay -race TestReplayWorkspaceRetainsHalt \
  --require-subtest={fresh,installed}
node tools/run-go-tests.mjs ./internal/replay -race TestFinalizedConflictBeforeBlobRetrieval \
  TestPendingConflictReadRetry TestFreshConflictWriteFailure TestReplayWorkspaceRequiresClosedGeneration TestReplayRegistrationRequiresSync
node tools/run-go-tests.mjs ./storage -race TestConflictEvidencePages TestReplayCandidateCoverage
node tools/run-go-tests.mjs ./storage -race TestWalkUnsignedHeights \
  --require-subtest={genesis,snapshot,signed,at_snapshot,no_remaining_sidecar}
node tools/run-go-tests.mjs ./storage -race TestCanonicalHistoryStorage --require-subtest={native,accepted}

node tools/run-go-tests.mjs ./node -race TestFinalizedSettlementOfSeveralBatches \
  --require-subtest={authenticated_endpoints_only,observer_certificate_retains_independent_signer_evidence} \
  --require-subtest={proof_then_observer,observer_then_proof,proof_then_signer,signer_then_proof} \
  --require-subtest={observer_before_partial_proof,downgrade_during_intent} \
  --require-subtest={restart_at_interior_Batch_boundary,conflicting_finalized_Outbox}
node tools/run-go-tests.mjs ./node -race TestSignatureRangeAtomicRecovery \
  --require-subtest={checkpoint_prefix,replace_retained_proof,signature-intent,signature-height,execution,complete} \
  --require-subtest=retained_dependency_at_startup/{missing,corrupt,native_fallback}
node tools/run-go-tests.mjs ./node -race TestOverlappingSignatureConflict \
  --require-subtest={native,proof,observer}
node tools/run-go-tests.mjs ./node -race TestSnapshotCandidateConflict
node tools/run-go-tests.mjs ./node -race TestInstalledArchiveCandidate \
  --require-subtest={fresh_download,restart,duplicate_signed,duplicate_bundle}
node tools/run-go-tests.mjs ./node -race TestInheritedPlanObservation \
  --require-subtest={stage,overlap,proof,archive,live_node}
node tools/run-go-tests.mjs ./node -race TestArchiveSpanningConflict \
  --require-subtest={cursor_cannot_extend_coverage,covering_interval_after_detached_tip}
node tools/run-go-tests.mjs ./internal/noderun -race TestTentativeFinalityConflict \
  --require-subtest={witness_retry,relay_retry,incomplete_ancestry} \
  --require-subtest={missing_inline,missing_page,relay_missing_page,matching_source,invalid_source} \
  --require-subtest=local_{staged,rolling}_{archive,signed} --require-subtest=local_staged_stage \
  --require-subtest={resumed_publication,resumed_CL_candidate,untrusted_cursor} \
  --require-subtest={CL-only_candidate,earlier_published_endpoint,download,audit,rotation} \
  --require-subtest={audit,rotation}_CL_candidate{,_missing_page}
node tools/run-go-tests.mjs ./internal/noderun -race TestDownloadBeyondLocalPublication \
  --require-subtest={staged,rolling}
node tools/run-go-tests.mjs ./internal/noderun -race TestFinalizedGatewayWitnessFailover \
  --require-subtest={healthy,missing_manifest,missing_chunk,missing_signed_chunk} \
  --require-subtest={truncated_witness,truncated_signed_witness,unavailable_standby,both_invalid}
node tools/run-go-tests.mjs ./internal/noderun -race TestArchiveIndependentProofFallback \
  --require-subtest=observer_reconciles_after_proof_audit
node tools/run-go-tests.mjs ./internal/noderun -race TestArchiveSettlementConflict \
  TestArchivePruneSignedConflict TestHistoryOverlapAcrossStateRotation TestRejectedMountedHistory TestMountedUpdateConflict
