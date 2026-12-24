#!/usr/bin/env bash
# Export authenticated openings and committee samples without wallet or task state.
set -euo pipefail
work=${1:?window run directory required}
dest=${2:?checkpoint-history output directory required}
preset=$(jq -er .preset "$work/source/authority.json")
src=$work/window
[[ $preset == minimal ]] || { echo "Only minimal local captures are supported" >&2; exit 1; }
dest=$dest/minimal
[[ ! -e $dest ]] || { echo "Export into an empty directory to keep networks separate" >&2; exit 1; }
jq -e '.anchor==.restored and .recentID!=.historicalID' "$src/result.json" >/dev/null
jq -e --slurpfile ref "$src/reference.json" '
  (.updates|length)>0 and .header.hash==$ref[0].executionHash and
  (.light.data.finalized_header.beacon.slot|tonumber)==$ref[0].beaconSlot' "$src/finality.json" >/dev/null
out=$dest/window
mkdir -p "$out/source"
cp "$work/source/"{authority,evidence}.json "$out/source/"
cp "$src/"{baseline,recent-opening,recent-registration,recent.execution,target.execution,result,registrations,historical-opening,historical-registration}.json "$out/"
for name in target.block recent.block recent.state period.state historical.state; do
  gzip -cn "$src/$name.ssz" >"$out/$name.ssz.gz"
done
jq -n --slurpfile a "$work/source/authority.json" --slurpfile e "$src/finality.json" --slurpfile r "$src/reference.json" \
  '{authority:$a[0],evidence:$e[0],reference:$r[0]}' >"$dest/cross-period.json"
