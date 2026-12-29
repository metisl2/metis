#!/usr/bin/env bash
# Keep native History fixed while changing only the older program's
# permission to establish an invalid decision.
set -euo pipefail
work=$1
mkdir "$work/updates" "$work/native-h3"
cp "$work/history/"{1,2,3,4}.history.json "$work/updates/"
cp "$work/history/3.ssz" "$work/history/3.witness.rlp" "$work/native-h3/"
replay=(bash tools/da/replay-finalized.sh "$work" next)
if "${replay[@]}" "$work/missing" --history "$work/updates" > "$work/missing.json" 2>"$work/missing.log"; then
  echo "Accepted unapproved H3 penalty" >&2
  exit 1
fi
jq -e --slurpfile batch "$work/first.batch.json" '
  .VerifiedThrough==0 and .CommonHead.H==0 and .Gap.Height==3 and
  .Gap.BatchID==$batch[0].ID and .Gap.Reason=="native invalid candidate required"
' "$work/missing.json" >/dev/null
test ! -e "$work/missing/genesis"
"${replay[@]}" "$work/rejudged" --history "$work/updates" --native-records "$work/native-h3" > "$work/rejudged.json"
jq -e --slurpfile head "$work/head.json" '.CommonHead==$head[0] and .VerifiedThrough==5 and .Gap==null' "$work/rejudged.json"
jq '.NativeProveInvalidPayload=true' "$work/history-approval.json" > "$work/both.json"
export METIS_RECOVERY_APPROVAL="$PWD/$work/both.json"
"${replay[@]}" "$work/both" --history "$work/updates" > "$work/both-head.json"
cmp "$work/rejudged.json" "$work/both-head.json"
METIS_PENALTY_PROGRAMS="$PWD/$work" go test -tags metis_dev_recovery -v -count=1 ./internal/noderun -run '^TestHistoricalPenaltyApproval$'
METIS_PENALTY_PROGRAMS="$PWD/$work" node tools/run-go-tests.mjs ./internal/recoveryarchive -tags=metis_dev_recovery TestDomainLocalPenalty TestPenaltyRetirement
METIS_PENALTY_PROGRAMS="$PWD/$work" go test -tags metis_dev_recovery -v -count=1 ./node -run '^TestPublicPenaltyRangeRestart$'
