#!/usr/bin/env bash
# Continue the finished Generic chain from its signed tip; keep both source roots and every NORMAL record.
set -euo pipefail
work=$(cd "${1:?Generic work directory required}" && pwd)
archive="$work/eviction-observations"
out="$work/eviction"
db="$work/eviction-observations-db"
mkdir -p "$archive" "$out"
capture_l1=(go run ./tools/devnet/l1-history --network "$work/source" --seed-source-anchor)
if [[ ! -f "$out/collector-initialized" ]]; then
  sources=("$work"/observations/*.history.json)
  if [[ -f "${sources[0]}" ]]; then
    if [[ ! -d "$db" ]]; then
      # Publish the imported prefix only after every interval verifies.
      (
        staging=$(mktemp -d "$work/.l1-eviction-import.XXXXXX")
        trap 'rm -r -- "$staging"' EXIT
        go run ./cmd/metis-node history l1 import --network "$work/source" --l1-history-dir "$staging/archive" --seed-source-anchor "${sources[@]}"
        mv "$staging/archive" "$db"
      )
    fi
    cp "${sources[@]}" "$archive/"
  fi
  touch "$out/collector-initialized"
fi
capture(){
  local exported
  exported=$(mktemp -d "$work/.l1-eviction.XXXXXX")
  "${capture_l1[@]}" --l1-history-dir "$db" --l1-references "$work/sources.json" --count "$1" --output "$exported/history"
  cp "$exported"/history/*.history.json "$archive/"
  rm -r -- "$exported"
}
if [[ ! -f "$out/first.json" ]]; then
  node tools/bridge/eviction-send.mjs "$work" "$out/first.json"
fi
first=$(jq -er .number "$out/first.json")
for ((anchor=1;;anchor++)); do
  file=$(printf '%s/%06d.history.json' "$archive" "$anchor")
  if [[ ! -f "$file" ]]; then capture "$anchor"; fi
  height=$(jq -er .Evidence.header.number "$file")
  if ((height >= first)); then break; fi
done
if [[ ! -f "$out/second.json" ]]; then
  node tools/bridge/eviction-send.mjs "$work" "$out/second.json"
fi
# The two source roots sit a full 16-projection ring apart from their respective evictions.
capture "$((anchor+31))"
METIS_BRIDGE_RUN="$work" METIS_ORIGIN_EVICTION=online node tools/run-go-tests.mjs ./rpc TestArchivedOriginEviction \
  --require-subtest=prepared --require-subtest=indexed
