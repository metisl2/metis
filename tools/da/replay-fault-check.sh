#!/usr/bin/env bash
# Exercise corrupt L1 evidence and retry after a rejected replay workspace.
set -euo pipefail
work=$1
name=${2:-next}
export COMPOSE_PROJECT_NAME=${COMPOSE_PROJECT_NAME:-"metis-$(basename "$work" | tr '[:upper:].' '[:lower:]-')"}
source tools/da/archive-fixture.sh "$work"
accepted=$(jq -er .acceptedID "$work/$name.accepted.json")
through=$(jq -er .height "$work/$name.accepted.json")
evidence="$work/publication-evidence-$name"
run=$(mktemp -d "$work/replay-fault.XXXXXX")
go build -o "$run/" ./cmd/metis-node ./cmd/metis-da
common=(--network "$work/source" --route "$work/route.json" --accepted-id "$accepted" --through "$through")
cp -R "$evidence" "$run/corrupt"
publication=$(jq -er '.Ranges[0].Batches[0].Register.blockNumber' "$evidence/publications.json")
receipt="$run/corrupt/$((publication)).block.json"
jq '.Receipts[0].cumulativeGasUsed = "0x1"' "$receipt" > "$receipt.tmp"
mv "$receipt.tmp" "$receipt"
if "$run/metis-da" settlement publications verify "${common[@]}" --l1-evidence "$run/corrupt" > "$run/corrupt.log" 2>&1; then
  echo "Accepted a corrupt receipt under the archived execution header" >&2
  exit 1
fi
rg 'transactions or receipts differ from canonical header' "$run/corrupt.log" >/dev/null
# Mutate only the selected log. The authenticated block and receipts stay intact.
for field in data logIndex; do
  copy="$run/changed-$field"
  cp -R "$evidence" "$copy"
  jq --arg field "$field" '.Ranges[0].Batches[0].Blobs[0][$field] =
    (if $field=="data" then "0x"+("0"*63)+"1" else "0xffff" end)' \
    "$evidence/publications.json" > "$copy/publications.json"
  if "$run/metis-da" settlement publications verify "${common[@]}" --l1-evidence "$copy" > "$copy.log" 2>&1; then exit 1; fi
  rg 'settlement event is absent from its receipt' "$copy.log" >/dev/null
done
# A complete Accepted publication still needs a native proof for H1.
# Use a fresh datadir so neither prior replay nor the producer can supply it.
mkdir "$run/empty-history"
if "$run/metis-node" replay finalized "${common[@]}" --l1-evidence "$evidence" \
    --archive-config "$METIS_DA_ARCHIVE_CONFIG" --datadir "$run/missing-native" \
    --history "$run/empty-history" > "$run/missing-native.json" 2>"$run/missing-native.log"; then
  echo "Replay accepted an UPDATE without native History" >&2
  exit 1
fi
jq -e '.VerifiedThrough==0 and .CommonHead.H==0 and .Gap.Height==1 and
  (.Gap.Reason | contains("missing native UPDATE History"))' "$run/missing-native.json" >/dev/null
test ! -e "$run/missing-native/genesis"
cp -R "$work/history" "$run/interrupted-history"
printf '{' > "$run/interrupted-history/$through.history.json"
replay=("$run/metis-node" replay finalized "${common[@]}" --l1-evidence "$evidence" --archive-config "$METIS_DA_ARCHIVE_CONFIG" --datadir "$run/replay")
if "${replay[@]}" --history "$run/interrupted-history" > "$run/interrupted.json" 2>"$run/interrupted.log"; then
  echo "Replay accepted invalid history at H$through" >&2
  exit 1
fi
jq -e --argjson h "$through" '.VerifiedThrough==0 and .Gap.Height==$h and .CommonHead.H==0' "$run/interrupted.json" >/dev/null
test ! -e "$run/replay/genesis"
mkdir "$run/facts"
find "$work/history" -type f -name '*.history.json' -exec cp {} "$run/facts/" \;
"${replay[@]}" --history "$run/facts" --resume > "$run/resumed.json"
jq -e --slurpfile expected "$work/head.json" --argjson h "$through" '
  .CommonHead==$expected[0] and .VerifiedThrough==$h and .Gap==null
' "$run/resumed.json" >/dev/null
printf '%s\n' "$run"
