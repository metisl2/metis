#!/usr/bin/env bash
set -euo pipefail
work=$(mktemp -d "$1/reorg.XXXXXX")
batch=$2
api=$3
mkdir "$work/source"
cp "$1/source/"{manifest.json,authority.json,evidence.json,commitments.json,execution.l2state} "$work/source/"
for runtime in "$1/source"/0x*.bin; do
  if [[ -f "$runtime" ]]; then cp "$runtime" "$work/source/"; fi
done
anvil --host 127.0.0.1 --port 0 --chain-id 754157 --hardfork osaka > "$work/anvil.log" 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null || true; wait "$pid" || true' EXIT
until listen=$(sed -n 's/^Listening on //p' "$work/anvil.log") && [[ -n "$listen" ]]; do kill -0 "$pid"; sleep 0.1; done
jq -n --arg url "http://$listen" '{el0:$url,el1:$url}' > "$work/sources.json"
node tools/da/deploy-local.mjs "$work"
go test -c -o "$work/publish.test" ./internal/dapublisher
node tools/da/reorg-check.mjs "$work" "$batch" "$api" "$(jq -ers '.[0].ID' "$1/tail.jsonl")"
