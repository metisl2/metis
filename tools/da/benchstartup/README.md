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
revision under test. The historical startup comparison below uses
the export benchmark from `8a65c082` with a Go overlay for the older
production sources. For the later P1 and P2 measurements, use the
[sequential export comparison](#measure-sequential-transition-exports).
The historical single-row export leaf takes Replay inputs from the original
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
```

For the startup comparison, continue with these builds and runs.

```bash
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

## Measure sequential transition exports

Use the same two-interval fixture as above. Compare each revision's own
benchmark and production code. Use `phase=base` at `150f6c2d`, `phase=p1`
at `707731db`, and `phase=p2` at `955cc728` with the sequential reader.
The first two builds call the single-row API in a loop. The last creates
a new stream per export. All three verify the same independent inputs and write the
same JSON to a discard sink. Keep the scripts from the final revision,
use the Bash setup and `measure_startup` function above, and run only
the following measurements for this comparison. Run them serially.

```bash
go test -tags metis_dev_recovery -c -o "$out/$phase-node.test" ./node
measure_startup node "$phase" '^BenchmarkStartupRotation$/head=5/anchor=5/.*/unsigned=.*/^stream$/heights=.*/.*' 5
measure_startup node "$phase-scale" '^BenchmarkStartupTransitionScale$' 5
trace="$out/$phase-access"
python3 "$scripts/access.py" overlay "$trace"
go test -overlay="$trace/overlay.json" -tags metis_dev_recovery ./node \
  -run '^$' -bench '^BenchmarkStartupRotation$/head=5/anchor=5/releaseAll/unsigned=5/^stream$/heights=.*/^(first|repeat)$' \
  -benchtime=1x -count=1 -v > "$trace/stream.log" 2>&1
```

After all three revisions pass, join each run with its own samples and
collect the separate instrumentation results.

```bash
python3 "$scripts/report.py" "$out"/{base,base-scale,p1,p1-scale,p2,p2-scale}.log > "$out/transition-export.csv"
python3 "$scripts/access.py" "$out"/{base,p1,p2}-access/stream.log > "$out/transition-export-access.csv"
python3 - "$out/transition-export-access.csv" <<'PYTHON'
import csv, sys
with open(sys.argv[1]) as data:
    runs = list(csv.DictReader(data))
assert len(runs) == 24
for r in runs:
    length, mode = r["case"].split("heights=")[1].split("/")
    n = int(length)
    if r["phase"] == "base-access":
        continue
    batches = (1 if n <= 2 else 2) if mode == "first" else 0
    assert int(r["batch"]) == int(r["certificate"]) == int(r["accepted"]) == batches
    assert int(r["finality"]) == int(r["registration"]) == int(mode == "first")
    if r["phase"] == "p2-access":
        assert int(r["parent"]) == 1
        if mode == "repeat":
            assert int(r["row"]) == n
            assert list(map(int, r["replay_heights"].split())) == list(range(1, n + 1))
PYTHON
```

- `first` starts immediately after opening fresh stores. `repeat` starts
  after one complete untimed export of the same interval on the same
  open node. Neither includes open time. `openAndExport` times a fresh
  `OpenNodeContext` and the first export together. Fixture construction,
  loading expected inputs and closing the node stay outside all timers.
  No run flushes the operating system page cache.
- The H5 cases cover original signatures, releasing H1–H2 or H1–H5,
  offline recovery and a single independent proof. With both certificates,
  stop at H1, H2, H3 or H5 to distinguish the cost of crossing into a
  second interval. A partial read must still check the entire interval.
- Scale runs use a fresh read-only CL and EL view for 100, 1,000 or 10,000
  heights. One independent proof covers the full interval. H1 produces
  the only EL block. Synthetic rows after H2 link new headers but reuse
  H2's state root and Witness. The verifier accepts a test artifact.
  These runs isolate local verification and export work.
- The two result files should contain 90 medians of five operations and
  24 single traces. `parent` counts independent parent lookups, including
  the initial lookup by a stream. It excludes reuse of a verified head.
  `row` counts required Replay reads, including those during interval
  checks. On repetition the stream should read exactly the requested
  heights in order, with one parent lookup and no L1 or Batch checks.
  See the [measured results](../../../docs/plans/m5.md#sequential-transition-exports).

For a timing control, run the final binary before the baseline binary
with no sampler. Use the same fixture and keep these seven-run medians
separate from the resource table. Run the short cases first, then the
complete cases. The patterns below use the binary names from this guide.

```bash
(
  cd node
  for group in short full; do
    match='^heights=[12]$/^first$'
    if [[ $group == full ]]; then
      match='^heights=5$/^(first|repeat|openAndExport)$'
    fi
    for phase in p2 base; do
      "$out/$phase-node.test" -test.run='^$' \
        -test.bench="^BenchmarkStartupRotation$/head=5/anchor=5/releaseAll/unsigned=5/^stream$/$match" \
        -test.benchtime=1x -test.benchmem -test.count=7 -test.timeout=5m -test.v \
        > "$out/$phase-$group.log" 2>&1
    done
  done
)
```
