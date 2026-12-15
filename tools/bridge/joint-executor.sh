#!/usr/bin/env bash
set -euo pipefail
work=$1
run=$2
"$run/metis-executor" run --config "$work/executor-outage.json" --permission "$work/executor-permission.json" --interval 1s > "$run/executor.log" 2>&1 &
worker=$!
trap 'kill "$worker" 2>/dev/null || true; wait "$worker" || true' EXIT
deadline=$((SECONDS+120))
account="$work/executor-nonce.status.json"
proof="$work/unavailable-proof.status.json"
until [[ -s "$account" && -s "$proof" ]] &&
  jq -e '.pending.Versions | length==1 and .[0].Attempts==1 and .[0].SigningAttempts==1 and .[0].BroadcastAccepted' "$account" >/dev/null &&
  jq -e '(.lastError // "") | contains("503")' "$proof" >/dev/null; do
  kill -0 "$worker"; ((SECONDS<deadline)); sleep 0.2
done
cp "$account" "$run/executor-pending.json"
node tools/bridge/joint-receipt.mjs "$run" fund
until jq -e --slurpfile before "$run/before-crash.json" \
  '.task.BatchID==$before[0].task.BatchID and .task.Included.TxHash!=null and .nextNonce==($before[0].nextNonce+1) and .reservedWei=="0" and .lastError==null' "$run/status.json" >/dev/null; do
  kill -0 "$worker"; ((SECONDS<deadline)); sleep 0.2
done
jq -e --slurpfile prior "$run/executor-pending.json" \
  '.pending.Versions[0].Hash==$prior[0].pending.Versions[0].Hash and .pending.Versions[0].Attempts==1 and .reservedWei==$prior[0].reservedWei' "$account" >/dev/null
kill "$worker"; wait "$worker"
trap - EXIT
