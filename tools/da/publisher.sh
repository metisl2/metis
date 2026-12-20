# Dedicated encrypted development accounts created by deploy-local.mjs.
publish_position() {
  local role=$1 batch=$2 index=$3 prepared=$4 route=${5:-$work/route.json} rpc=${6:-} count=${7:-}
  local cfg="$work/$role.publish.json" account="$work/$role.account.json"
  jq --arg route "$route" --arg prepared "$prepared" --arg archive "$METIS_DA_ARCHIVE_CONFIG" --arg rpc "$rpc" \
    '.Route=$route | .Prepared=$prepared | .ArchiveConfig=$archive | if $rpc!="" then .RPC=$rpc else . end' "$account" > "$cfg"
  if [[ ! -f "$work/$role.initialized" ]]; then
    "$METIS_DA_BIN" tx init --config "$cfg" || return 1
    touch "$work/$role.initialized"
  fi
  local args=(--config "$cfg" --permission "$work/publication-permit.json")
  if [[ $index == all ]]; then
    "$METIS_DA_BIN" publisher publish "$batch" "${args[@]}" --all --timeout 30m
  elif [[ -n $count ]]; then
    "$METIS_DA_BIN" publisher publish "$batch" "${args[@]}" --index "$index" --count "$count"
  else
    "$METIS_DA_BIN" publisher publish "$batch" "${args[@]}" --index "$index" | jq -er '.carriers[0].txHash'
  fi
}
