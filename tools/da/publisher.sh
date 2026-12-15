# Dedicated encrypted development accounts created by deploy-local.mjs.
publish_position() {
  local role=$1 batch=$2 index=$3 prepared=$4 route=${5:-$work/route.json} rpc=${6:-}
  local cfg="$work/$role.publish.json" account="$work/$role.account.json"
  jq --arg route "$route" --arg prepared "$prepared" --arg archive "$METIS_DA_ARCHIVE_CONFIG" --arg rpc "$rpc" \
    '.Route=$route | .Prepared=$prepared | .ArchiveConfig=$archive | if $rpc!="" then .RPC=$rpc else . end' "$account" > "$cfg"
  if [[ ! -f "$work/$role.initialized" ]]; then
    "$METIS_DA_BIN" tx init --config "$cfg" || return 1
    touch "$work/$role.initialized"
  fi
  "$METIS_DA_BIN" publisher publish "$batch" --config "$cfg" --permission "$work/publication-permit.json" --index "$index" | jq -er .carrierTxHash
}
