#!/usr/bin/env bash
# Preserve the agreed Gloas tip and revalidate its signed envelope on both execution clients.
set -euo pipefail
action=$1
work=$2
record="$work/beacon-resume.json"
head_root() {
  curl -fsS --max-time 4 "$1/eth/v1/beacon/headers/head" |
    jq -er 'select(.execution_optimistic==false and .data.canonical).data.root'
}

# Late votes can advance Lighthouse finality across a pause before its
# archive catches up. Prysm then cannot replay the prior checkpoint.
# Use the first half of a minimal epoch and an envelope without sidecars.
pause_candidate() {
  local decision
  decision=$(curl -fsS --max-time 5 "$bn0/eth/v2/beacon/blocks/$1" |
    jq -er --argjson slots "$epoch_slots" '
      select(.version=="gloas").data.message |
      (.slot | tonumber) as $slot |
      (.body.signed_execution_payload_bid.message.blob_kzg_commitments | arrays | length) as $blobs |
      if ($slot % $slots) * 2 < $slots and $blobs == 0 then "ready" else "wait" end') || return 1
  [[ $decision == ready ]] || return 2
}

save_tip() {
  local root other
  root=$(head_root "$bn0") || return 1
  other=$(head_root "$bn1") || return 1
  [[ $root == "$other" ]] || return 1
  # A final proposal can arrive between the precheck and stopping both signers.
  if [[ $action == capture ]]; then
    pause_candidate "$root" || return $?
  fi
  curl -fsS --max-time 5 "$bn0/eth/v1/beacon/execution_payload_envelopes/$root" |
    jq -e --arg root "$root" --arg mode "$action" '
      select(.data.message.beacon_block_root==$root) |
      {root:$root,envelope:({signed_execution_payload_envelope:.data} +
        (if $mode=="capture" then {kzg_proofs:[],blobs:[]} else {} end))}' > "$record.tmp" || return 1
  mv "$record.tmp" "$record"
}

if [[ $action == recover ]]; then
  # After an unclean stop, rediscover the agreed executed head from both
  # retained databases while both validators are still offline.
  bn0=$3
  bn1=$4
  for ((i=0;i<120;i++)); do
    if save_tip; then exit 0; fi
    sleep 1
  done
  echo 'No common executed Gloas head after unclean shutdown. Both validators remain stopped.' >&2
  exit 1
fi
if [[ $action == capture ]]; then
  project=${COMPOSE_PROJECT_NAME:?}
  validators=("$project-prysm-validator-1" "$project-lighthouse-validator-1")
  running=$(docker inspect "${validators[@]}" | jq -er '[.[] | select(.State.Running)] | length')
  if ((running == 0)) && [[ -s "$record" ]]; then exit 0; fi
  if ((running != 2)); then
    echo 'Cannot plan a pause without both running validators.' >&2
    exit 1
  fi
  bn0=$(jq -er .bn0 "$work/sources.json")
  bn1=$(jq -er .bn1 "$work/sources.json")
  source tools/l1/committee.sh
  check_committee shutdown
  for ((attempt=0;attempt<12;attempt++)); do
    # Wait while both validators can still propose and attest.
    pause_candidate head || {
      status=$?
      if ((status != 2)); then exit 1; fi
      sleep "$slot_seconds"
      continue
    }
    docker stop "${validators[@]}" >/dev/null
    for ((i=0;i<45;i++)); do
      if save_tip; then exit 0; else status=$?; fi
      if ((status == 2)); then break; fi
      sleep 1
    done
    # Resume only for a new candidate, never on an API outage.
    if ((status != 2 || attempt == 11)); then break; fi
    docker start "${validators[@]}" >/dev/null
    sleep 4
  done
  echo 'Timed out waiting for a common, executed, blob-free Gloas head early in the epoch' >&2; exit 1
fi
[[ $action == restore ]]
bn=$3
el=$4
root=$(jq -er .root "$record")
number=$(jq -er '.envelope.signed_execution_payload_envelope.message.payload.block_number' "$record")
hash=$(jq -er '.envelope.signed_execution_payload_envelope.message.payload.block_hash' "$record")
for ((i=0;i<120;i++)); do
  header=$(curl -fsS --max-time 4 "$bn/eth/v1/beacon/headers/head") || { sleep 1; continue; }
  if [[ $(jq -r .data.root <<<"$header") == "$root" ]]; then
    if jq -e '.execution_optimistic==false and .data.canonical' <<<"$header" >/dev/null &&
      [[ $(cast block "$number" --field hash --rpc-url "$el") == "$hash" ]]; then exit 0; fi
    if jq -e '.envelope.blobs == []' "$record" >/dev/null; then
      jq -c .envelope "$record" | curl -fsS --max-time 10 -H 'Content-Type: application/json' -H 'Eth-Consensus-Version: gloas' -H 'Eth-Blob-Data-Included: true' --data-binary @- "$bn/eth/v1/beacon/execution_payload_envelopes" >/dev/null || true
    fi
  fi
  sleep 1
done
echo "Beacon node $bn did not revalidate the saved Ethereum head $root" >&2; exit 1
