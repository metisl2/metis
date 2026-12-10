#!/usr/bin/env bash
# Compare recovery from the same immutable V1 carriers with both Go implementations.
set -euo pipefail
cd "$(dirname "$0")/../.."
root=$PWD
baseline=4b8b515684323448cdf81c91719d2c762cf3e6fe
merkle=ba78e5054c25df5da051b2ef936b7a62515be48c
fixture=spec/testvectors/settlement-capacity/history.tar.gz
samples=5
coverage_iterations=5000
archive_iterations=3
mkdir -p build
work=$(mktemp -d "$PWD/build/da-recovery-benchmark.XXXXXX")
echo "Recovery benchmark artifacts: ${work#"$root"/}"
mkdir "$work/old" "$work/current" "$work/fixture"
echo "Comparing flat-list $baseline with Merkle $merkle"
git archive "$baseline" | tar -x -C "$work/old"
git archive "$merkle" | tar -x -C "$work/current"
tar -xzf "$work/current/$fixture" -C "$work/fixture" gloas.blobs gloas.inputs.json history

for variant in old current; do
  tree="$work/$variant"
  python3 - "$tree" "$root/tools/da/benchrecovery" "$work/$variant-overlay.json" "$variant" <<'PY'
import json
import sys
from pathlib import Path

tree, source, overlay = map(Path, sys.argv[1:4])
overlay.write_text(json.dumps({"Replace": {
    str(tree / "internal/l1sync/benchmark_recovery_test.go"): str(source / "recovery_test.go.in"),
    str(tree / "internal/l1sync/benchmark_recovery_variant_test.go"): str(source / f"{sys.argv[4]}_test.go.in"),
}}))
PY
  (cd "$tree"; go test -overlay "$work/$variant-overlay.json" -c -o "$work/$variant.test" ./internal/l1sync)
done

run_sample() {
  METIS_DA_BENCHMARK_FIXTURE="$work/fixture" "$work/$1.test" \
      -test.run '^$' -test.bench '^BenchmarkDARecovery$/^[0-9]+$/^coverage$' \
      -test.benchtime "${coverage_iterations}x" -test.cpu 1 >> "$work/$1.txt"
  METIS_DA_BENCHMARK_FIXTURE="$work/fixture" "$work/$1.test" \
      -test.run '^$' -test.bench '^BenchmarkDARecovery$/^[0-9]+$/^archive$' \
      -test.benchtime "${archive_iterations}x" -test.cpu 1 >> "$work/$1.txt"
}
# Alternate the order to reduce drift between the paired samples.
cd "$work/current/internal/l1sync"
for ((sample=0; sample<samples; sample++)); do
  if (( sample % 2 == 0 )); then
    run_sample old
    run_sample current
  else
    run_sample current
    run_sample old
  fi
done
python3 "$root/tools/da/benchrecovery/summarize.py" "$work" "$samples" \
    "$coverage_iterations" "$archive_iterations" | tee "$work/summary.tsv"
