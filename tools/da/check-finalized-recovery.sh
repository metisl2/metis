#!/usr/bin/env bash
# Use a single completed two-range deployment. No live L1 or S3 is required.
set -euo pipefail
export METIS_RETENTION_FIXTURE="$PWD/$1" METIS_ACCEPTED_ARCHIVE="$PWD/$1"
shift

# settlement-live sets development tags globally. Override them explicitly
# for the default build, retaining any caller-supplied test flags.
unset METIS_RECOVERY_APPROVAL
node tools/run-go-tests.mjs ./internal/publication "$@" -tags= TestProductionIgnoresDevelopmentAuthority
node tools/run-go-tests.mjs ./internal/dabuilder "$@" -tags= TestFinalizedExportSelection
node tools/run-go-tests.mjs ./internal/dabuilder "$@" -tags= TestFinalizedNativeFallback \
  --require-subtest=unverified_progress/{lower_target,stale_checkpoint} \
  --require-subtest=same_state_different_AcceptedID \
  --require-subtest=export_conflict/{full,suffix} \
  --require-subtest=authenticated_endpoint_handoff/{mounted,missing_manifest,attached_certificate}
node tools/run-go-tests.mjs ./cmd/metis-da "$@" -tags= TestReplayCheckpointAcceptedOutput
node tools/run-go-tests.mjs ./cmd/metis-da "$@" -tags= TestOfflineExportRequiresPairedFlags \
  --require-subtest={missing_evidence,missing_target,empty_evidence,zero_target}

export METIS_RECOVERY_APPROVAL="$METIS_RETENTION_FIXTURE/recovery-approval.json"
node tools/run-go-tests.mjs ./internal/publication "$@" -tags=metis_dev_recovery TestDevelopmentRecoveryApproval \
  --require-subtest=different_{program,version,codec} \
  --require-subtest={genesis,network,address,instance,history_instance,proxy_code,registry_code,registry} \
  --require-subtest={signing_authorization,wrong_historical_verifier}
node tools/run-go-tests.mjs ./internal/dabuilder "$@" -tags=metis_dev_recovery TestFinalizedPreparedReuse \
  --require-subtest={snapshot_from_recovered_history,duplicate_delivery_after_publication} \
  --require-subtest={withdrawal_before_commit,withdrawal_on_restart,offline_export,missing_proof_page}
node tools/run-go-tests.mjs ./internal/l1sync "$@" -tags=metis_dev_recovery TestFinalizedIndexOpenings
node tools/run-go-tests.mjs ./internal/noderun "$@" -tags=metis_dev_recovery TestFinalizedArchiveMaintenance \
  --require-subtest=finalized_replay_overlap \
  --require-subtest=independent_unsigned_mounts/{a,b} \
  --require-subtest=unapproved_Gateway_fallback \
  --require-subtest=peer_after_signature_retirement/rotate_across_finalized_suffix \
  --require-subtest=earlier_signer_approval_withdrawn \
  --require-subtest=earlier_signer_approval_withdrawn/Prepared_custody \
  --require-subtest=mounted_endpoints/{H2,H5,unknown_target} \
  --require-subtest=sparse_audit/{no_endpoints,end_only,both_endpoints} \
  --require-subtest=rotated_recovery_approval \
  --require-subtest=rotated_recovery_approval/{missing_reference,complete_independent_proof} \
  --require-subtest=offline_signature_proof
