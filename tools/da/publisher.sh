# Dedicated encrypted development accounts created by deploy-local.mjs.
publish_group() {
  local role=$1 batch=$2 group=$3 prepared=$4 route=${5:-$work/route.json} rpc=${6:-}
  local cfg="$work/$role.publish.json" account="$work/$role.account.json"
  jq --arg route "$route" --arg prepared "$prepared" --arg archive "$METIS_DA_ARCHIVE_CONFIG" --arg rpc "$rpc" \
    '.Route=$route | .Prepared=$prepared | .ArchiveConfig=$archive | if $rpc!="" then .RPC=$rpc else . end' "$account" > "$cfg"
  if [[ ! -f "$work/$role.initialized" ]]; then
    "$METIS_DA_BIN" tx init --config "$cfg" || return 1
    touch "$work/$role.initialized"
  fi
  local args=(--config "$cfg" --permission "$work/publication-permit.json")
  if [[ $group == all ]]; then
    "$METIS_DA_BIN" publisher publish "$batch" "${args[@]}" --all --timeout 30m
  else
    "$METIS_DA_BIN" publisher publish "$batch" "${args[@]}" --group "$group"
  fi
}

single_carrier() {
  jq -er 'select(.state=="included" and (.carriers|length)==1) | .carriers[0].txHash'
}
