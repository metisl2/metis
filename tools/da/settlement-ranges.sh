#!/usr/bin/env bash
set -euo pipefail
work=$1
export METIS_DA_BIN="$PWD/$work/metis-da"
export METIS_CHECK_ARCHIVE_GATE=1
route="$work/route.json"
for name in first next; do
  through=2; if [[ "$name" == next ]]; then through=5; fi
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
  node tools/da/accept-local.mjs "$work" "$name"
  if [[ $name == first && -z ${2:-} ]]; then
    # Simulate interruption after inclusion but before the local receipt was saved.
    cp "$work/window/settlement-first.json" "$work/first.checkpoint.json"
    node tools/da/check-local-resume.mjs "$work" first
  fi
  if [[ ${2:-} == snapshot && $name == first ]]; then
    block=$(cast receipt "$(jq -er .transactionHash "$work/first.accepted.json")" blockNumber --rpc-url "$el")
    jq -e --argjson block "$block" '(.carriers|length)>0 and all(.carriers[]; .blockNumber < $block)' "$work/next.publication.json" >/dev/null
    node tools/genesis/register-checkpoint.mjs "$work" consume-accepted "$(jq -er .acceptedID "$work/first.accepted.json")"
    METIS_DA_PREFIX="$PWD/$work" node tools/run-go-tests.mjs ./internal/noderun TestDAFinalizedColdPrefix \
      --require-subtest=authenticate --require-subtest=restart
    node tools/da/check-finalized.mjs "$work" prefix
    jq -e '.restart.Result.Finalized.H==2 and .restart.Result.daFinalized.H==5' "$work/da-prefix.json" >/dev/null
  fi
done
if [[ ${2:-} == safe ]]; then
  (export METIS_SAFE_REPLAY_RUN="$PWD/$work"
   cd cmd/metis-node
   node ../../tools/run-go-tests.mjs TestSafeDAReplayOnEthereum -- "$METIS_SAFE_REPLAY_RUN/safe.test")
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
if [[ ${2:-} == snapshot ]]; then
  METIS_ACCEPTED_ARCHIVE="$PWD/$work" node tools/run-go-tests.mjs ./cmd/metis-da TestReplayCheckpointAcceptedOutput
fi
bash tools/da/replay-finalized.sh "$work" next "$work/recovered" > "$work/recovered.json"
jq -e --slurpfile expected "$work/head.json" '.CommonHead==$expected[0] and .VerifiedThrough==5 and .Gap==null' "$work/recovered.json" >/dev/null
METIS_RETENTION_FIXTURE="$PWD/$work" node tools/run-go-tests.mjs ./internal/dabuilder TestFinalizedPreparedReuse \
  --require-subtest=snapshot_from_recovered_history \
  --require-subtest=duplicate_delivery_after_publication \
  --require-subtest=withdrawal_before_commit --require-subtest=withdrawal_on_restart \
  --require-subtest=offline_export --require-subtest=missing_proof_page
METIS_RETENTION_FIXTURE="$PWD/$work" node tools/run-go-tests.mjs ./internal/dabuilder TestFinalizedNativeFallback \
  --require-subtest=unverified_progress/lower_target --require-subtest=unverified_progress/stale_checkpoint \
  --require-subtest=same_state_different_AcceptedID \
  --require-subtest=authenticated_endpoint_handoff/mounted \
  --require-subtest=authenticated_endpoint_handoff/missing_manifest \
  --require-subtest=authenticated_endpoint_handoff/attached_certificate
METIS_RETENTION_FIXTURE="$PWD/$work" node tools/run-go-tests.mjs ./internal/l1sync TestFinalizedIndexOpenings
if [[ ${2:-} == safe ]]; then
  "$work/metis-node" replay finalized --network "$work/source" --route "$work/route.json" \
    --l1-evidence "$work/publication-evidence-next" --l1-references "$work/sources.json" \
    --accepted-id "$accepted" --through 5 --history "$work/history" \
    --datadir "$work/recovered-from-beacon" > "$work/recovered-from-beacon.json"
  jq -e --slurpfile archive "$work/recovered.json" '. == $archive[0]' "$work/recovered-from-beacon.json" >/dev/null
fi
METIS_GENESIS_SOURCE_DIR="$PWD/$work/source" METIS_RECOVERED_SETTLEMENT="$PWD/$work" node tools/run-go-tests.mjs ./rpc TestRecoveredSettlementRPC
bash tools/da/check-accepted.sh "$PWD/$work"
if [[ ${2:-} == snapshot ]]; then
  METIS_ACCEPTED_ARCHIVE="$PWD/$work" node --test tools/da/check-accepted-selection.mjs
fi

node tools/genesis/register-checkpoint.mjs "$work" audit
checkpoint=$(jq -er .checkpoint "$work/first.accepted.json")
inclusion=$(jq -er 'select(.finalized.blockHash != null) | .inclusion.transactionHash' "$work"/window/inclusion-*-"$checkpoint".json)
payer=$(jq -er .registrar "$route")
el=$(jq -er .el0 "$work/sources.json")
sender=$(cast rpc eth_getTransactionByHash "$inclusion" --rpc-url "$el" | jq -er .from)
test "$(cast to-check-sum-address "$sender")" = "$payer"
jq -e '.pending==[] and .alerts==[] and .nonce>=2' "$work/window/registration-status.json" >/dev/null

METIS_RETENTION_FIXTURE="$PWD/$work" node tools/run-go-tests.mjs ./internal/noderun TestFinalizedArchiveMaintenance \
  --require-subtest=finalized_replay_overlap \
  --require-subtest=independent_unsigned_mounts/a --require-subtest=independent_unsigned_mounts/b \
  --require-subtest=unapproved_Gateway_fallback \
  --require-subtest=peer_after_signature_retirement/rotate_across_finalized_suffix \
  --require-subtest=earlier_signer_approval_withdrawn \
  --require-subtest=mounted_endpoints/H2 \
  --require-subtest=mounted_endpoints/H5 \
  --require-subtest=mounted_endpoints/unknown_target \
  --require-subtest=sparse_audit/no_endpoints \
  --require-subtest=sparse_audit/end_only \
  --require-subtest=sparse_audit/both_endpoints \
  --require-subtest=rotated_recovery_approval \
  --require-subtest=offline_signature_proof \
  --require-subtest=earlier_signer_approval_withdrawn/Prepared_custody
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
