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
mkdir "$work/old" "$work/current" "$work/fixture" "$work/samples"
echo "Comparing flat-list $baseline with Merkle $merkle"
git archive "$baseline" | tar -x -C "$work/old"
git archive "$merkle" | tar -x -C "$work/current"
tar -xzf "$work/current/$fixture" -C "$work/fixture" gloas.blobs gloas.inputs.json history

for variant in old current; do
  tree="$work/$variant"
  node tools/da/benchrecovery/overlay.mjs "$work" "$variant"
  (cd "$tree"; go test -overlay "$work/$variant-overlay.json" -c -o "$work/$variant.test" ./internal/l1sync)
done

run_sample() {
  METIS_DA_BENCHMARK_FIXTURE="$work/fixture" "$work/$1.test" \
      -test.run '^$' -test.bench '^BenchmarkDARecovery$/^[0-9]+$/^coverage$' \
      -test.benchtime "${coverage_iterations}x" -test.cpu 1 > "$work/samples/$1-$2.coverage.txt"
  METIS_DA_BENCHMARK_FIXTURE="$work/fixture" "$work/$1.test" \
      -test.run '^$' -test.bench '^BenchmarkDARecovery$/^[0-9]+$/^archive$' \
      -test.benchtime "${archive_iterations}x" -test.cpu 1 > "$work/samples/$1-$2.archive.txt"
}
# Alternate the order to reduce drift between the paired samples.
cd "$work/current/internal/l1sync"
for ((sample=1; sample<=samples; sample++)); do
  if (( sample % 2 == 1 )); then
    run_sample old "$sample"
    run_sample current "$sample"
  else
    run_sample current "$sample"
    run_sample old "$sample"
  fi
done
node "$root/tools/da/benchrecovery/summarize.mjs" "$work" "$samples" \
    "$coverage_iterations" "$archive_iterations" | tee "$work/summary.tsv"
