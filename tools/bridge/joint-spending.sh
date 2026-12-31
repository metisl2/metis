#!/usr/bin/env bash
# Publish a prefix independently of the later settlement batch, while the
# public Metis pool receives the live signed delivery on the same deployment.
set -euo pipefail
work=$1
# The Hub upgrade and preceding Settlement and Registry upgrades are now
# finalized and included in the applied L1 origin.
METIS_PROXY_UPGRADE_DIR="$PWD/$work" node tools/run-go-tests.mjs ./internal/l1sync TestProxyUpgradeHistory | tee "$work/proxy-upgrade-history.log"
run=$(mktemp -d "$work/joint.XXXXXX")
source tools/da/archive-fixture.sh "$work"
bin="$work/metis-da"
"$bin" builder build --route "$work/route.json" --archive "$run/archive" --network "$work/source" \
  --datadir "$work/producer" --through "$(jq -er .H "$work/head.json")" > "$run/batch.json"
id=$(jq -ers 'select(length==1) | .[0].ID' "$run/batch.json")
go build -o "$run/metis-executor" ./cmd/metis-executor
"$bin" archive serve --archive "$run/archive" --listen 127.0.0.1:0 > "$run/listen" &
server=$!
worker=
cleanup(){
  for pid in "$worker" "$server"; do
    if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" || true; fi
  done
}
trap cleanup EXIT
deadline=$((SECONDS+120))
until [[ -s "$run/listen" ]]; do kill -0 "$server"; ((SECONDS<deadline)); sleep 0.2; done
status="$run/status.json"
config="$run/account.json"
jq --arg status "$status" --arg archive "$METIS_DA_ARCHIVE_CONFIG" --arg api "http://$(cat "$run/listen")" \
  '.MinBalanceWei=1000000000000000000 | .ArchiveConfig=$archive | .Prepared=$api | .StatusFile=$status | .Recovery.PollInterval="1s"' \
  "$work/publisher.account.json" > "$config"
rpc=$(jq -er .RPC "$config")
sender=$(jq -er .Domain.Sender "$config")
nonce=$(cast nonce "$sender" --block pending --rpc-url "$rpc")
for i in 1 2; do "$bin" publisher enqueue "$id" --group 0 --config "$config" >/dev/null; done
start_low(){
  "$bin" publisher run --config "$config" --permission "$work/publication-permit.json" >> "$run/publisher.log" 2>&1 &
  worker=$!
  until [[ -s "$status" ]] && jq -e --arg id "$id" --argjson n "$nonce" \
    '.task.BatchID==$id and .lastError=="balance" and .reservedWei=="0" and .pending==null and .nextNonce==$n and .task.Nonce==null' "$status" >/dev/null; do
    kill -0 "$worker"; ((SECONDS<deadline)); sleep 0.2
  done
  test "$(cast nonce "$sender" --block pending --rpc-url "$rpc")" = "$nonce"
}
start_low
kill -KILL "$worker"
wait "$worker" || test "$?" = 137
worker=
mv "$status" "$run/before-crash.json"
start_low
# The delivery process runs both Executor services and funds the publisher
# only after observing its live pending transaction during the proof outage.
METIS_JOINT_RUN="$run" METIS_BRIDGE_STEP=deliver-l2 node tools/run-go-tests.mjs ./rpc TestBridgeLiveStep
kill "$worker"; wait "$worker"; worker=
"$bin" tx report --config "$config" --nonce "$nonce" > "$run/report.json"
node tools/bridge/joint-receipt.mjs "$run"
