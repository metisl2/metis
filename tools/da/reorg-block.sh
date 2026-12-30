#!/usr/bin/env bash
# A synced head can precede execution validation of a historical Gloas bid.
set -euo pipefail
beacon=$1
slot=$2
hash=$3
deadline=$((SECONDS+120))
while ((SECONDS < deadline)); do
  block=$(curl -fsS --max-time 5 "$beacon/eth/v2/beacon/blocks/$slot")
  state=$(jq -er --arg slot "$slot" --arg hash "$hash" '
    if .version != "gloas" or .data.message.slot != $slot or
       .data.message.body.signed_execution_payload_bid.message.block_hash != $hash
    then error("Unexpected Gloas block at slot " + $slot)
    elif .execution_optimistic == false then "verified"
    elif .execution_optimistic == true then "pending"
    else error("Missing execution status at slot " + $slot) end' <<< "$block")
  if [[ $state == verified ]]; then
    printf '%s\n' "$block"
    exit 0
  fi
  sleep 1
done
echo "Execution still optimistic at slot $slot for $hash after 120s" >&2
exit 1
