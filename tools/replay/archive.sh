#!/usr/bin/env bash
set -euo pipefail

archive=${1:?expected archive name}
case "$archive" in
  normal|consensus|source|gloas|distributed|funds) ;;
  *) echo "unknown archive: $archive" >&2; exit 2 ;;
esac

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
tar -xzf "spec/testvectors/$archive-history.tar.gz" -C "$work"
head="$work/head.json"
case "$archive" in
  normal|consensus)
    count=5
    if [[ $archive == normal ]]; then count=100; fi
    head="spec/testvectors/$archive-head.json"
    ;;
  source|gloas)
    count=5
    l1_history=(go run ./cmd/metis-node history l1)
    "${l1_history[@]}" import --network "$work" --l1-history-dir "$work/l1-history" --seed-source-anchor "$work/1.history.json" "$work/2.history.json"
    "${l1_history[@]}" verify --network "$work" --l1-history-dir "$work/l1-history" --count 2
    ;;
  distributed|funds)
    count=$(node -p 'JSON.parse(require("node:fs").readFileSync(process.argv[1], "utf8")).H' "$head")
    ;;
esac
go run ./cmd/metis-node replay signed --network "$work" --records "$work" --datadir "$work/replay" --through "$count" --expected-head "$head"

export METIS_REPLAY_HISTORY_DIR="$work"
case "$archive" in
  gloas)
    bash tools/nextest.sh run --locked -p metis-protocol --test consensus --no-tests=fail -- --exact publication_history
    bash tools/nextest.sh run --locked -p metis-protocol --test consensus --no-tests=fail -- --exact replaceable_finality_evidence
    node tools/run-go-tests.mjs ./l1source TestGloasCapture
    ;;
  distributed|funds)
    bash tools/nextest.sh run --locked -p metis-protocol --test consensus --run-ignored=only --no-tests=fail -- --exact "${archive}_history"
    ;;
esac
