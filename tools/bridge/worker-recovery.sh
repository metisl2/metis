#!/usr/bin/env bash
# Run on a live Generic development deployment after the final historical publication.
set -euo pipefail
work=${1:?Generic deployment required}
run=$(mktemp -d "$work/worker-recovery.XXXXXX")
bin="$run/metis-da"
go build -o "$bin" ./cmd/metis-da
batch=$(jq -er .ID "$work/${2:-static-history}.batch.json")
snapshot="$run/status.json"
config="$run/account.json"
permit="$work/publication-permit.json"
# Start a new observation account on the existing relay. This fixture never
# spends from the relay. The authorized carrier is already on the canonical chain.
jq --arg status "$snapshot" --arg queue "$run/tasks" \
  '.TaskDirectory=$queue | .StatusFile=$status | .Recovery.PollInterval="2s" | .Prepared="http://127.0.0.1:0"' \
  "$work/relay.account.json" > "$config"
if [[ ! -e "$work/relay.initialized" ]]; then
  "$bin" tx init --config "$config"
  touch "$work/relay.initialized"
fi
rpc=$(jq -er .RPC "$config")
sender=$(jq -er .Domain.Sender "$config")
before=$(cast nonce "$sender" --block pending --rpc-url "$rpc")
server=
worker=
cleanup(){
  for pid in "$worker" "$server"; do
    if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" || true; fi
  done
}
trap cleanup EXIT
# Stall the Prepared read at the request boundary so the real client times out.
node --input-type=module -e '
  import {createServer} from "node:http";
  const s = createServer(() => {});
  s.listen(0, "127.0.0.1", () => console.log(s.address().port));
' > "$run/stall" &
server=$!
deadline=$((SECONDS+30))
until [[ -s "$run/stall" ]]; do kill -0 "$server"; ((SECONDS < deadline)); sleep 0.1; done
jq --arg api "http://127.0.0.1:$(cat "$run/stall")" '.Prepared=$api | .Recovery.RPCTimeout="2s"' "$config" > "$run/stalled.json"
# A failed one-shot read must retain a watch even before the first signature.
if "$bin" publisher publish "$batch" --group 0 --timeout 8s --config "$run/stalled.json" --permission "$permit" >"$run/attempt" 2>&1; then
  echo 'expected Prepared outage' >&2
  exit 1
fi
grep -q '^Error: context deadline exceeded$' "$run/attempt"
jq -e --arg id "$batch" '.state=="pending" and .batchID==$id and .groupIndex==0 and .missingGroups==[0] and (has("offset")|not) and (has("count")|not)' <(grep '^{' "$run/attempt") >/dev/null
kill "$server"; wait "$server" 2>/dev/null || true; server=
jq -e --arg id "$batch" '.task.BatchID==$id and .task.Nonce==null and .lastError=="unavailable"' "$snapshot" >/dev/null
"$bin" publisher run --config "$config" >"$run/outage.log" 2>&1 &
worker=$!
# Replay the signed bridge delivery in an independent Metis pool, including
# insufficient spending authority, a restart, and real receipt settlement.
METIS_EXECUTOR_INDEX="$work/executor-ethereum" METIS_EXECUTOR_ARCHIVE="$work" \
  go test -count=1 ./internal/executorrun -run '^TestSignedBridgeArchive$' -v >"$run/execution.log" 2>&1
kill -0 "$worker"
jq -e --arg id "$batch" '.task.BatchID==$id and .canObserve and (.canSend|not) and .reservedWei=="0" and .lastError=="unavailable"' "$snapshot" >/dev/null
kill "$worker"; wait "$worker"; worker=
"$bin" archive serve --archive "$work/archive" --listen 127.0.0.1:0 > "$run/listen" &
server=$!
deadline=$((SECONDS+90))
until [[ -s "$run/listen" ]]; do kill -0 "$server"; ((SECONDS < deadline)); sleep 0.1; done
jq --arg api "http://$(cat "$run/listen")" '.Prepared=$api' "$config" > "$run/healthy.json"
config="$run/healthy.json"
"$bin" publisher run --config "$config" >"$run/healthy.log" 2>&1 &
worker=$!
wait_covered(){
  until jq -e --arg id "$batch" '.task.BatchID==$id and .task.Included.TxHash!=null and .task.Nonce==null and .lastError==null and .reservedWei=="0"' "$snapshot" >/dev/null; do
    kill -0 "$worker"; ((SECONDS < deadline)); sleep 0.2
  done
}
wait_covered
carrier=$(jq -er '.task.Included.TxHash' "$snapshot")
for attempt in 1 2; do "$bin" publisher enqueue "$batch" --group 0 --config "$config" >/dev/null; done
until [[ ! -e "$run/tasks/$batch-group-0.json" ]] && jq -e --arg id "$batch" '
  .task.Intake | .State=="accepted" and .BatchID==$id and .GroupIndex==0
' "$snapshot" >/dev/null; do kill -0 "$worker"; ((SECONDS < deadline)); sleep 0.2; done
wait_covered
test "$(jq -er .task.Included.TxHash "$snapshot")" = "$carrier"
test "$(cast nonce "$sender" --block pending --rpc-url "$rpc")" = "$before"
jq -n --arg carrier "$carrier" --argjson nonce "$before" '{carrier:$carrier,unchangedRelayNonce:$nonce}' > "$run/result.json"
cat "$run/result.json"
