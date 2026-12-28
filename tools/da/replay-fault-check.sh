#!/usr/bin/env bash
# Exercise corrupt L1 evidence and retry after a rejected replay workspace.
set -euo pipefail
work=$1
name=${2:-next}
run=$(mktemp -d "$work/replay-fault.XXXXXX")
if (( $# > 2 )); then
  [[ $# == 4 && $3 == --snapshot-datadir ]] || { echo "usage: $0 WORK [next [--snapshot-datadir H2]]" >&2; exit 2; }
fi
live=false
if [[ -n ${COMPOSE_PROJECT_NAME:-} || -n ${METIS_DA_ARCHIVE_CONFIG:-} ]]; then
  source tools/da/archive-fixture.sh "$work"
  if [[ -n ${COMPOSE_PROJECT_NAME:-} ]]; then live=true; fi
else
  # The live gate removes its archive volume. Restore only these two
  # exports into a disposable bucket for a later, independent replay.
  source tools/executor/static-store.sh
  trap m7_stop_store EXIT
  export METIS_DA_ARCHIVE_CONFIG="$run/archive.json"
  jq -n --arg bucket "$M7_BUCKET" --arg endpoint "$M7_ORIGIN" \
    '{Bucket:$bucket,Endpoint:$endpoint,Region:"us-east-1",Prefix:"replay"}' > "$METIS_DA_ARCHIVE_CONFIG"
  for batch in first next; do
    key=$(jq -er '.Manifest.networkInstanceId+"/"+.ID' "$work/$batch.batch.json")
    jq -e '(.BlobVersionedHashes|length)==1' "$work/$batch.batch.json" >/dev/null
    aws --endpoint-url "$M7_ORIGIN" s3 cp --quiet "$work/$batch.blobs" "s3://$M7_BUCKET/replay/$key/blobs/0"
  done
fi
accepted=$(jq -er .acceptedID "$work/$name.accepted.json")
through=$(jq -er .height "$work/$name.accepted.json")
evidence="$work/publication-evidence-$name"
export METIS_RECOVERY_APPROVAL="$work/recovery-approval.json"
go build -tags metis_dev_recovery -o "$run/" ./cmd/metis-node ./cmd/metis-da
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
cp -R "$work/history" "$run/interrupted-history"
printf '{' > "$run/interrupted-history/$through.history.json"
replay=("$run/metis-node" replay finalized "${common[@]}" --l1-evidence "$evidence" --archive-config "$METIS_DA_ARCHIVE_CONFIG")
if (( $# == 4 )); then replay+=(--snapshot-datadir "$4"); fi
if "${replay[@]}" --datadir "$run/replay" --history "$run/interrupted-history" > "$run/interrupted.json" 2>"$run/interrupted.log"; then
  echo "Replay accepted invalid history at H$through" >&2
  exit 1
fi
jq -e --arg id "$accepted" --argjson h "$through" --slurpfile batch "$work/$name.batch.json" '
  .TargetAcceptedID==$id and .VerifiedThrough==0 and .Gap.Height==$h and .Gap.BatchID==$batch[0].ID and .CommonHead.H==0
' "$run/interrupted.json" >/dev/null
test ! -e "$run/replay/genesis"
mkdir "$run/facts"
find "$work/history" -type f -name '*.history.json' -exec cp {} "$run/facts/" \;
retry=("${replay[@]}" --datadir "$run/replay" --history "$run/facts")
if (( $# < 4 )); then retry+=(--resume); fi
"${retry[@]}" > "$run/resumed.json"
jq -e --arg id "$accepted" --slurpfile expected "$work/head.json" --argjson h "$through" '
  .TargetAcceptedID==$id and .CommonHead==$expected[0] and .VerifiedThrough==$h and .Gap==null
' "$run/resumed.json" >/dev/null
go build -o "$run/production" ./cmd/metis-node
mkdir "$run/material"
for h in 3 5; do
  dest="$run/gap-$h"
  if "$run/production" "${replay[@]:1}" --datadir "$dest" --history "$run/facts" --native-records "$run/material" > "$dest.json" 2> "$dest.log"; then
    echo "Unapproved replay passed without H$h candidate" >&2
    exit 1
  fi
  jq -e --argjson h "$h" --slurpfile batch "$work/next.batch.json" '
    .CommonHead.H==0 and .VerifiedThrough==0 and .Gap.Height==$h and
    .Gap.BatchID==$batch[0].ID and (.Gap.Reason|startswith("native invalid candidate required"))
  ' "$dest.json" >/dev/null
  test ! -e "$dest/genesis"
  cp "$work/history/$h.ssz" "$work/history/$h.witness.rlp" "$run/material/"
done
# A native-only recovery still has to reopen its finalized publication.
"$run/production" "${replay[@]:1}" --datadir "$run/native" --history "$run/facts" --native-records "$run/material" > "$run/native.json"
"$run/production" replay finalized "${common[@]}" --l1-evidence "$evidence" --archive-config "$METIS_DA_ARCHIVE_CONFIG" --datadir "$run/native" --resume > "$run/native-resume.json"
for result in native native-resume; do
  jq -e --slurpfile original "$run/resumed.json" '.==$original[0]' "$run/$result.json" >/dev/null
done
if (( $# == 4 )); then
  printf '%s\n' "$run"
  exit
fi
# The signed prefix has no DA cursor. Every decoded height still has to
# validate explicit supplements against its own original parent.
prefix="$run/prefix"
"$run/metis-node" replay signed --network "$work/source" --datadir "$prefix" \
  --records "$work/history" --through 4 > "$run/signed-prefix.json"
generation=$(readlink "$prefix/genesis")
mkdir "$run/wrong-parent" "$run/extra" "$run/truncated"
cp "$work/history/1.history.json" "$run/wrong-parent/2.history.json"
cp "$work/history/2.history.json" "$run/extra/5.history.json"
printf '{' > "$run/truncated/2.history.json"
for fault in truncated wrong-parent extra; do
  height=2
  batch=first
  if [[ $fault == extra ]]; then height=5; batch=next; fi
  if "${replay[@]}" --resume --datadir "$prefix" --history "$run/$fault" > "$run/$fault.json" 2> "$run/$fault.log"; then
    echo "Accepted invalid $fault History at H$height" >&2
    exit 1
  fi
  jq -e --arg id "$accepted" --argjson h "$height" --slurpfile batch "$work/$batch.batch.json" --slurpfile prefix "$run/signed-prefix.json" '
    .TargetAcceptedID==$id and .VerifiedThrough==0 and .CommonHead==$prefix[0] and .Gap.Height==$h and .Gap.BatchID==$batch[0].ID
  ' "$run/$fault.json" >/dev/null
  test "$(readlink "$prefix/genesis")" = "$generation"
  test ! -e "$prefix/genesis/da-replay-checkpoint.json"
done
# Check the CL-only H2 proposal against the original Published, advance from
# H4 to H5, and reopen the installed generation without any source files.
# A confirmed cursor may skip already checked supplements, including H2.
mkdir "$run/matching"
cp "$work/history/2.alternate.history.json" "$run/matching/2.history.json"
jq -se '
  map(.Evidence.light.data) |
  .[0].finalized_header.beacon == .[1].finalized_header.beacon and
  .[0].attested_header.beacon != .[1].attested_header.beacon
' "$work/history/2.history.json" "$run/matching/2.history.json" >/dev/null
"${replay[@]}" --resume --datadir "$prefix" --history "$run/matching" > "$run/resumed-prefix.json"
"${replay[@]}" --resume --datadir "$prefix" --history "$run/truncated" > "$run/reopened.json"
for result in resumed-prefix reopened; do
  jq -e --arg id "$accepted" --slurpfile original "$run/resumed.json" '
    .TargetAcceptedID==$id and .==$original[0]
  ' "$run/$result.json" >/dev/null
done
# An ordinary build must not honor a local development approval.
if "$run/production" "${replay[@]:1}" --datadir "$run/unapproved" > "$run/unapproved.json" 2> "$run/unapproved.log"; then
  echo "Production replay used the development approval" >&2
  exit 1
fi
jq -e --slurpfile batch "$work/first.batch.json" '
  .CommonHead.H==0 and .VerifiedThrough==0 and .Gap.Height==1 and
  .Gap.BatchID==$batch[0].ID and .Gap.Reason=="missing published source interval"
' "$run/unapproved.json" >/dev/null
test ! -e "$run/unapproved/genesis"
# Summaries and Blobs need replay inputs. Transition export additionally
# requires the original native UPDATE proofs. Repair only the closed copy.
for dir in archive producer recovered; do cp -R "$work/$dir" "$run/$dir"; done
export_inputs() {
  local node=$1 output=$2
  shift 2
  "$run/metis-da" inputs export "$(jq -er .ID "$work/first.batch.json")" "$(jq -er .ID "$work/next.batch.json")" "$@" \
    --route "$work/route.json" --archive "$run/archive" --network "$work/source" \
    --datadir "$run/$node" --blobs "$run/$output.blobs" > "$run/$output.json"
}
export_transitions() {
  export_inputs "$@" --transitions "$run/$2.jsonl"
}
archived=(--l1-evidence "$evidence" --accepted-id "$accepted")
if export_transitions producer wrong-id --l1-evidence "$evidence" --accepted-id "$(jq -er .acceptedID "$work/first.accepted.json")" 2>"$run/wrong-id.log"; then
  echo "Exported H5 with an H2 AcceptedID" >&2
  exit 1
fi
grep -Fq 'publication evidence authenticates a different target' "$run/wrong-id.log"
test ! -e "$run/wrong-id.blobs"
test ! -e "$run/wrong-id.jsonl"
export_transitions producer producer "${archived[@]}"
"$run/metis-da" inputs export "$(jq -er .ID "$work/next.batch.json")" "${archived[@]}" \
  --route "$work/route.json" --archive "$run/archive" --network "$work/source" \
  --datadir "$run/producer" --blobs "$run/suffix.blobs" > "$run/suffix.json"
cmp "$work/next.inputs.json" "$run/suffix.json"
cmp "$work/next.blobs" "$run/suffix.blobs"
if "$live"; then
  export_transitions producer live
  for ext in json jsonl blobs; do cmp "$run/producer.$ext" "$run/live.$ext"; done
fi
export_inputs recovered summary "${archived[@]}"
for ext in json blobs; do cmp "$run/producer.$ext" "$run/summary.$ext"; done
test ! -e "$run/summary.jsonl"
if export_transitions recovered recovered "${archived[@]}" 2>"$run/missing.log"; then
  echo "Exported a DA-only UPDATE without native History" >&2
  exit 1
fi
grep -Fq 'missing UPDATE history at H1' "$run/missing.log"
for h in 1 2 3 4; do
  "$run/metis-node" history restore-source --network "$work/source" --datadir "$run/recovered" \
    --height "$h" --history "$work/history"
done
if export_transitions recovered missing-penalty "${archived[@]}" 2>"$run/missing-penalty.log"; then
  echo "Exported missing H5 candidate opening" >&2
  exit 1
fi
grep -Fq 'transition at H5: penalty candidate' "$run/missing-penalty.log"
test ! -e "$run/missing-penalty.jsonl"
test ! -e "$run/missing-penalty.blobs"
for h in 5 3; do
  "$run/metis-node" history restore-candidate --network "$work/source" --datadir "$run/recovered" \
    --height "$h" --records "$run/material"
done
export_transitions recovered recovered "${archived[@]}"
for ext in json jsonl blobs; do cmp "$run/producer.$ext" "$run/recovered.$ext"; done
printf '%s\n' "$run"
