#!/usr/bin/env bash
set -euo pipefail

work=$1
# Indexed delivery must reconcile reservations and receipts even during backoff.
required=(
  --require-subtest=independent_Applied_wallet
  --require-subtest=balance_after_DA/{first_send,exact_replay}
  --require-subtest=indexed_replay_preflight
  --require-subtest=balance_outage_still_settles_receipts
  --require-subtest=reuse_nonce_after_removing_additional_source
  --require-subtest=rebuild_settled_outcomes_after_changing_approved_source
  --require-subtest=nonce_conflict_during_queue_backoff
)
if [[ $2 == bridge ]]; then
  # The Generic fixture delivers a three-message batch across two roots.
  required+=(
    --require-subtest=disabled_after_{signing,signing_last_approval,unknown_broadcast,accepted_broadcast}
    --require-subtest=lost_cancellation_signature_then_replay
    --require-subtest=capped_new_batch_preserves_later_receipt
    --require-subtest=active_{batch,single}_preserves_earlier_receipts
  )
fi
METIS_EXECUTOR_INDEX="$work/executor-ethereum" METIS_EXECUTOR_ARCHIVE="$work" \
  node tools/run-go-tests.mjs ./internal/executorrun TestSignedBridgeArchive "${required[@]}"
