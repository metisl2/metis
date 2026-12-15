config="$work/network/consensus/config.yaml"
preset=$(sed -n 's/^PRESET_BASE: "\([^"]*\)"$/\1/p' "$config")
[[ "$preset" == "${L1_PRESET:-$preset}" ]] || { echo "L1_PRESET differs from the existing genesis" >&2; exit 1; }
source tools/l1/prysm-images.sh
