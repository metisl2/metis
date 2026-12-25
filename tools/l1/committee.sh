# Sourced after selecting the local work directory and primary Beacon endpoint.
# A running head alone does not establish that both clients retained a
# complete chain of signed updates from the original trusted checkpoint.
read -r epoch_slots period_epochs < <(
  curl -fsS --max-time 3 "$bn0/eth/v1/config/spec" |
    jq -er '.data | [.SLOTS_PER_EPOCH, .EPOCHS_PER_SYNC_COMMITTEE_PERIOD] | map(tonumber) | @tsv'
)
period_slots=$((epoch_slots * period_epochs))
slot_seconds=$(jq -er .slotSeconds "$work/source/authority.json")
# The saved tip is the last possible proposal before both signers stopped.
# Even an immediate proposal needs a strictly later signature in the same
# period. Finality and participation still have to be verified after restart.
check_resume_period() {
  local slot now="$1" genesis missing current_slot
  slot=$(jq -er '.envelope.signed_execution_payload_envelope.message.payload.slot_number | tonumber' "$work/beacon-resume.json") || return 1
  genesis=$(jq -er '.beaconGenesis.genesis_time | tonumber' "$work/source/authority.json") || return 1
  missing=$((slot / period_slots + 1))
  current_slot=$(((now - genesis) / slot_seconds))
  if (((current_slot + 1) / period_slots > missing)); then
    echo "Missing sync committee period $missing after saved slot $slot (now slot $current_slot). Keep the original trusted checkpoint. Both validators remain stopped." >&2
    return 1
  fi
}

check_committee() {
  local deadline=$((SECONDS + 2 * period_slots * slot_seconds))
  go test -c -o "$work/committee.test" ./l1source || return 1
  until METIS_COMMITTEE_L1="$work" METIS_COMMITTEE_AFTER="${2:-}" "$work/committee.test" -test.v -test.run '^TestLiveCommittee$' >"$work/$1.committee.log" 2>&1 &&
      grep -q '^--- PASS: TestLiveCommittee ' "$work/$1.committee.log"; do
    if ((SECONDS >= deadline)); then cat "$work/$1.committee.log" >&2; return 1; fi
    sleep 2
  done
  cat "$work/$1.committee.log"
}
