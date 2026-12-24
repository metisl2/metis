#!/usr/bin/env bash
# Export authenticated openings and committee samples without wallet or task state.
set -euo pipefail
work=${1:?window run directory required}
dest=${2:?checkpoint-history output directory required}
preset=$(jq -er .preset "$work/source/authority.json")
src=$work/window
case "$preset" in
  mainnet) jq -e '.version=="gloas"' "$src/committee.json" >/dev/null ;;
  minimal)
    dest=$dest/minimal
    jq -e '.anchor==.restored and .recentID!=.historicalID' "$src/result.json" >/dev/null
    jq -e --slurpfile ref "$src/reference.json" '
      (.updates|length)==1 and .header.hash==$ref[0].executionHash and
      (.light.data.finalized_header.beacon.slot|tonumber)==$ref[0].beaconSlot' "$src/finality.json" >/dev/null ;;
  *) echo "Unsupported preset: $preset" >&2; exit 1 ;;
esac
out=$dest/window
mkdir -p "$out/source"
cp "$work/source/"{authority,evidence}.json "$out/source/"
cp "$src/"{baseline,recent-opening,recent-registration,target.execution}.json "$out/"
for name in target.block recent.state; do
  gzip -cn "$src/$name.ssz" >"$out/$name.ssz.gz"
done
if [[ $preset == minimal ]]; then
  cp "$src/"{result,registrations,historical-opening,historical-registration}.json "$out/"
  for name in period.state historical.state; do
    gzip -cn "$src/$name.ssz" >"$out/$name.ssz.gz"
  done
  jq -n --slurpfile a "$work/source/authority.json" --slurpfile e "$src/finality.json" --slurpfile r "$src/reference.json" \
    '{authority:$a[0],evidence:$e[0],reference:$r[0]}' >"$dest/period-one.json"
else
  gzip -cn "$src/recent.block.ssz" >"$out/recent.block.ssz.gz"
  cp "$src/recent.execution.json" "$out/"
  jq -n --slurpfile a "$work/source/authority.json" --slurpfile e "$work/source/evidence.json" --slurpfile u "$src/committee.json" \
    '{authority:$a[0],evidence:$e[0],update:$u[0]}' >"$dest/prysm-committee.json"
fi
