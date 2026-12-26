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
if "${replay[@]}" --datadir "$run/replay" --history "$run/interrupted-history" > "$run/interrupted.json" 2>"$run/interrupted.log"; then
  echo "Replay accepted invalid history at H$through" >&2
  exit 1
fi
jq -e --argjson h "$through" --slurpfile batch "$work/$name.batch.json" '
  .VerifiedThrough==0 and .Gap.Height==$h and .Gap.BatchID==$batch[0].ID and .CommonHead.H==0
' "$run/interrupted.json" >/dev/null
test ! -e "$run/replay/genesis"
mkdir "$run/facts"
find "$work/history" -type f -name '*.history.json' -exec cp {} "$run/facts/" \;
"${replay[@]}" --datadir "$run/replay" --history "$run/facts" --resume > "$run/resumed.json"
jq -e --slurpfile expected "$work/head.json" --argjson h "$through" '
  .CommonHead==$expected[0] and .VerifiedThrough==$h and .Gap==null
' "$run/resumed.json" >/dev/null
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
  jq -e --argjson h "$height" --slurpfile batch "$work/$batch.batch.json" --slurpfile prefix "$run/signed-prefix.json" '
    .VerifiedThrough==0 and .CommonHead==$prefix[0] and .Gap.Height==$h and .Gap.BatchID==$batch[0].ID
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
go build -o "$run/production" ./cmd/metis-node
if "$run/production" "${replay[@]:1}" --datadir "$run/unapproved" > "$run/unapproved.json" 2> "$run/unapproved.log"; then
  echo "Production replay used the development approval" >&2
  exit 1
fi
jq -e --slurpfile batch "$work/first.batch.json" '
  .CommonHead.H==0 and .VerifiedThrough==0 and .Gap.Height==1 and
  .Gap.BatchID==$batch[0].ID and .Gap.Reason=="missing published source interval"
' "$run/unapproved.json" >/dev/null
test ! -e "$run/unapproved/genesis"
# A native-only recovery still has to reopen its finalized publication.
"$run/production" "${replay[@]:1}" --datadir "$run/unapproved" --history "$run/facts" > "$run/native.json"
"$run/production" "${replay[@]:1}" --datadir "$run/unapproved" --resume > "$run/native-resume.json"
for result in native native-resume; do
  jq -e --slurpfile original "$run/resumed.json" '.==$original[0]' "$run/$result.json" >/dev/null
done
# Export needs the original UPDATE proofs. Repair a closed copy and
# compare every transition, Prepared summary and Blob to the signed producer.
for dir in archive producer recovered; do cp -R "$work/$dir" "$run/$dir"; done
export_inputs() {
  "$run/metis-da" inputs export "$(jq -er .ID "$work/first.batch.json")" "$(jq -er .ID "$work/next.batch.json")" \
    --route "$work/route.json" --archive "$run/archive" --network "$work/source" \
    --datadir "$run/$1" --transitions "$run/$1.jsonl" --blobs "$run/$1.blobs" > "$run/$1.json"
}
export_inputs producer
if export_inputs recovered 2>"$run/missing.log"; then
  echo "Exported a DA-only UPDATE without native History" >&2
  exit 1
fi
grep -Fq 'missing UPDATE history at H1' "$run/missing.log"
for h in 1 2 3 4; do
  "$run/metis-node" history restore-source --network "$work/source" --datadir "$run/recovered" \
    --height "$h" --history "$work/history"
done
export_inputs recovered
for ext in json jsonl blobs; do cmp "$run/producer.$ext" "$run/recovered.$ext"; done
printf '%s\n' "$run"
