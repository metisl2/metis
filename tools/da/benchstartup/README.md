# Measure startup after state rotation

Build the contracts and generate one [fee-bearing settlement run](../../../docs/development.md#da-packing-and-settlement-fixtures)
with `bash tools/da/settlement-live.sh snapshot`. Use the same controlled
two-interval H5 run for all binaries. Keep the development approval, route,
native Accepted openings, source, signed history with head.json, first and
next settlement files and publication-evidence-next together. The H2
snapshot.json and trust.json from the run's snapshot subdirectory must
be available as `snapshot/snapshot.json` and `snapshot/trust.json`.
If the run generated a unique snapshot directory, link it as `snapshot`
inside a private copy of the fixture. The measurements use local stores
and loopback services. Each leaf validates its checkpoint or returned data.

Build the two packages separately at the baseline benchmark revision
`3a495260` and at the revision under test. Run the binaries from the
respective package directories. Keep the comparison scripts from the
revision under test. For the export comparison use the same current
`node/startup_rotation_bench_test.go` on both builds. The baseline used a
Go overlay for the older production sources with this benchmark file
unchanged. Its additional export leaf takes Replay inputs from the original
signed files before timing the sequential Builder `WriteTransition` calls.
It includes Witness and Source loading and JSON encoding to a discard sink.

The following commands use Bash from the repository
root with Python 3.10 or later. Set `work` to the fixture directory,
`results` to a new output directory shared by the two builds and `scripts`
to the absolute path of this directory from the revision under test.
Set `phase=before` for the baseline and `phase=after` for the changed
startup. Each run needs a fresh log name. The baseline overlay below
uses the benchmark from the measured export revision `8a65c082`.

```bash
set -eu
mkdir -p "$results"
out=$(cd "$results" && pwd)
export METIS_RETENTION_FIXTURE=$(cd "$work" && pwd)
export METIS_STARTUP_HEIGHTS=10000,100000,1000000
build_flags=(-tags metis_dev_recovery -c)
if [[ $phase == before ]]; then
  file=node/startup_rotation_bench_test.go
  git show "8a65c082:$file" > "$out/rotation.go"
  python3 - "$file" "$out/rotation.go" > "$out/export-overlay.json" <<'PYTHON'
import json, os, sys
print(json.dumps({"Replace": {os.path.abspath(sys.argv[1]): sys.argv[2]}}))
PYTHON
  build_flags+=("-overlay=$out/export-overlay.json")
fi
for package in node internal/l1sync; do
  go test "${build_flags[@]}" -o "$out/$phase-${package##*/}.test" "./$package"
done
measure_startup() (
  package=$1 label=$2 pattern=$3 repeats=$4
  cd "$package"
  "$out/$phase-${package##*/}.test" -test.run='^$' -test.bench="$pattern" \
    -test.benchtime=1x -test.benchmem -test.count="$repeats" \
    -test.timeout=1h -test.v > "$out/$label.log" 2>&1 &
  bench=$!
  python3 "$scripts/resources.py" "$out/$label.log" "$bench" &
  sampler=$!
  wait "$bench"
  wait "$sampler"
)
scripts=${scripts:-"$PWD/tools/da/benchstartup"}
if [[ $phase == before ]]; then
  prefix=matrix
  indexes=l1-baseline
  stream=export-before
else
  prefix=control
  indexes=l1-optimized
  stream=export-final
fi
measure_startup node "$prefix" '^BenchmarkStartupPrefix$' 1
measure_startup node "$phase" '^BenchmarkStartupRotation$/head=5/anchor=.*/.*/unsigned=.*/^(open|history|reopenRecovery|replaySuffix|snapshotBase)$/^(first|repeat|sequential|concurrent)$' 5
measure_startup node "$stream" '^BenchmarkStartupRotation$/head=5/anchor=.*/.*/unsigned=.*/^history$/^export$' 5
measure_startup internal/l1sync "$indexes" '^BenchmarkStartup(Indexes|Observer)$' 5
```

The prefix benchmark creates one compacted database with one million
released heights followed by one million signed heights. Allow several
GiB for it. To reuse an existing compacted store of the same width, set
`METIS_STARTUP_PREFIX` to its absolute directory before running the control.
Keep default filesystem caching. The first pass opens a fresh Pebble cache.
The repeat uses the same open database. Both explicitly run the historical
scan, even on revisions where startup no longer needs it.

`resources.py` uses Darwin's `proc_pid_rusage` V2. Run the binary directly
without the sampler for portable Go timing, CPU, allocations and high-water
RSS. The sampler polls at 1 ms intervals. A very short operation can fit
between two polls. For paired resource reports, keep the verbose logs
and their matching CSVs and run the following command once.

```bash
python3 "$scripts/report.py" "$out"/{matrix,control,before,after,l1-baseline,l1-optimized,export-before,export-final}.log > "$out/measured.csv"
```

## Count dependencies separately

Run the following once per source revision with the same H5 fixture.
Use `label=before-access` and `label=final-access` respectively. The
overlay locates each observation site exactly once and adds temporary
event output. It leaves the repository sources unchanged. Run the test
packages separately so the events of the measured operation stay ordered.

```bash
trace="$out/$label"
python3 "$scripts/access.py" overlay "$trace"
go test -overlay="$trace/overlay.json" -tags metis_dev_recovery ./node \
  -run '^$' -bench '^BenchmarkStartupRotation$/head=5/anchor=.*/.*/unsigned=.*/^(open|history)$/^(first|repeat)$' \
  -benchtime=1x -count=1 -v > "$trace/out.log" 2>&1
go test -overlay="$trace/overlay.json" -tags metis_dev_recovery ./internal/l1sync \
  -run '^$' -bench '^BenchmarkStartup(Indexes|Observer)$' \
  -benchtime=1x -count=1 -v > "$trace/l1.log" 2>&1
```

After both successful runs, use
`python3 "$scripts/access.py" "$out"/{before,final}-access/{out,l1}.log > "$out/access.csv"`.
Compare with the [acceptance evidence](../../../docs/plans/m5.md#authentication-after-state-rotation).
The counters identify prefix iterator creation, required Replay row reads
and heights, certificate and journal loads, range summaries, stored
transitions, L1 registration openings and DA restoration. They do not
count operating system disk reads. Concurrent samples are timed with
the uninstrumented binary. The independent coalescing test counts the
actual work shared by one hundred waiters.
