config="$work/network/consensus/config.yaml"
preset=$(sed -n 's/^PRESET_BASE: "\([^"]*\)"$/\1/p' "$config")
[[ "$preset" == "${L1_PRESET:-$preset}" ]] || { echo "L1_PRESET differs from the existing genesis" >&2; exit 1; }
grep -q '^GLOAS_FORK_EPOCH: 0$' "$config" && jq -e '.config.osakaTime == 0 and .config.amsterdamTime == 0' "$work/network/execution/genesis.json" >/dev/null ||
  { echo "Expected Gloas and Amsterdam at genesis. Use a new L1 data directory." >&2; exit 1; }
source tools/l1/prysm-images.sh
