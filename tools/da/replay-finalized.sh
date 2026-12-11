#!/usr/bin/env bash
set -euo pipefail
work=$1
name=$2
destination=$3
source tools/da/archive-fixture.sh "$work"
accepted=$(jq -er .acceptedID "$work/$name.accepted.json")
through=$(jq -er .height "$work/$name.accepted.json")
proofs="$work/accepted-finality"
if [[ -f "$proofs/$accepted.authentication.json" ]]; then
  checkpoint=$(jq -er .checkpoint "$proofs/$accepted.authentication.json")
else
  candidate=$(find "$proofs" -name "$accepted.*.result.json" | sort | head -1)
  checkpoint=$(jq -er .checkpoint "$candidate")
fi
go build -o "$work/" ./cmd/metis-node ./cmd/metis-da
publications=("$work/metis-da" settlement publications)
source_flags=(--network "$work/source" --route "$work/route.json" --accepted-id "$accepted")
evidence="$work/publication-evidence-$name"
if [[ ! -d "$evidence" ]]; then
  deadline=$((SECONDS+120))
  until "${publications[@]}" collect "${source_flags[@]}" --l1-references "$work/sources.json"     --checkpoint-id "$checkpoint" --registration "$proofs/$checkpoint.registration.json"     --accepted-evidence "$proofs/$accepted.$checkpoint.evidence.json" --l1-evidence "$evidence"; do
    (( SECONDS < deadline )) || exit 1
    sleep 2
  done
fi
"${publications[@]}" verify "${source_flags[@]}" --l1-evidence "$evidence" --through "$through" > "$work/$name.verified-publication.json"
"$work/metis-node" replay finalized "${source_flags[@]}" --l1-evidence "$evidence" --through "$through"   --history "$work/history" --datadir "$destination" --archive-config "$METIS_DA_ARCHIVE_CONFIG" "${@:4}"
