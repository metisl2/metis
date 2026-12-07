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
    l1_history=(go run ./cmd/metis-replay l1-history --source "$work" --archive "$work/l1-history")
    "${l1_history[@]}" --seed-source-anchor --import "$work/1.history.json,$work/2.history.json"
    "${l1_history[@]}" --verify --count 2
    ;;
  distributed|funds)
    count=$(node -p 'JSON.parse(require("node:fs").readFileSync(process.argv[1], "utf8")).H' "$head")
    ;;
esac
go run ./cmd/metis-replay files --network "$work" --history "$work" --datadir "$work/replay" --count "$count" --expected-head "$head"

export METIS_REPLAY_HISTORY_DIR="$work"
case "$archive" in
  gloas)
    cargo test --locked -p metis-protocol --test consensus publication_history
    cargo test --locked -p metis-protocol --test consensus replaceable_finality_evidence
    go test -count=1 ./l1source -run TestGloasCapture
    ;;
  distributed|funds)
    cargo test --locked -p metis-protocol --test consensus "${archive}_history" -- --ignored
    ;;
esac
