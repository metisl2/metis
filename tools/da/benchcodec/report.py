"""Check the paired runs, then print per-Batch and per-workload measurements."""

import argparse
import csv
import json
from pathlib import Path
from statistics import median
import sys


spec = json.loads((Path(__file__).resolve().parents[3] / "spec/da-proven-replay.json").read_text())
limits = spec["batchStream"]
packing = spec["blobPacking"]
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("run", type=Path)
parser.add_argument("--compact-baseline", action="store_true",
                    help="compare two CompactRecord implementations on the same signed inputs")
args = parser.parse_args()
root = args.run
old, new = root / "old", root / "new"
if not __debug__:
    raise SystemExit("Enable Python assertions to verify the measurements.")


def compare(pattern):
    files = {p.name for p in old.glob(pattern)}
    assert files and files == {p.name for p in new.glob(pattern)}
    for name in files:
        assert (old / name).read_bytes() == (new / name).read_bytes(), name


def rows(path):
    with path.open() as source:
        return [{k: int(v) if v.isdigit() else v for k, v in row.items()}
                for row in csv.DictReader(source)]


def key(row):
    return f"{row['sample']}-{row['mode']}-{row['start'] - 1}"


def load(path):
    rust = {(r["sample"], r["round"]): r for r in rows(path / "rust.csv")}
    batches = {}
    for i in range(1, 6):
        trial = rows(path / f"go-{i}.csv")
        assert set(batches) == set(map(key, trial)) or i == 1
        for row in trial:
            name = key(row)
            r = rust.pop((name, i))
            row.update({"rust" + k: v for k, v in r.items() if k.endswith("Ns")})
            row["heights"] = row["end"] - row["start"] + 1
            series = batches.setdefault(name, [])
            if series:
                assert all(series[0][k] == row[k] for k in fixed), name
            series.append(row)
    assert not rust
    return batches


def check_layout(path, name, row, records):
    # Include the outer extent and the complete dictionary in all three sums.
    stream = path / f"{name}.stream"
    with stream.open("rb") as f:
        extent = int.from_bytes(f.read(4), "little")
    assert stream.stat().st_size == row["L"] <= limits["maxEncodedBytes"], name
    overhead = row["L"] - extent
    assert overhead >= 8, name
    encoded, compact, expanded = 0, overhead, overhead
    height = row["start"]
    for i, segment in enumerate(row["segments"].split(";"), 1):
        count, codec, q, size = map(int, segment.split(":"))
        group = [records[row["sample"], row["mode"], h] for h in range(height, height + count)]
        assert group and all(r["segment"] == i and r["batch"] == row["start"] for r in group), name
        assert q == sum(4 + r["wire"] for r in group), name
        canonical = sum(4 + r["canonical"] for r in group)
        assert max(q, canonical) <= limits["maxExpandedSegmentBytes"], name
        assert (codec == 0 and size == q) or (codec == 1 and size < q), name
        encoded += 22 + size
        compact += q
        expanded += canonical
        height += count
    assert height == row["end"] + 1 and encoded == extent, name
    assert compact == row["Q"] <= limits["maxExpandedBytes"], name
    assert expanded == row["R"] <= limits["maxExpandedBytes"], name
    assert expanded == overhead + 4 * row["heights"] + row["ssz"], name
    capacity = packing["payloadBytesPerBlob"]
    assert 0 <= row["tail"] == row["blobs"] * capacity - row["L"] < capacity, name
    assert row["blobs"] <= limits["maxBlobs"] and row["tx"] == (row["blobs"] + 5) // 6, name
    assert row["groups"] == 1 + (row["L"] - 1) // packing["payloadBytesPerGroup"], name


def check_steps(path, name, row):
    data = (path / f"{name}.fold").read_bytes()
    source = (path / f"{name}.source").read_bytes()
    assert len(source) == 96 * row["heights"] and len(data) >= len(source) + 4, name
    # The carrier's dictionary precedes the step triples. The reference was
    # computed in the opposite build without reading any carrier data.
    steps = data[-len(source):]
    for i in range(row["heights"]):
        for j, field in enumerate(("Replay", "Auth", "BlockID")):
            pos = 96 * i + 32 * j
            assert steps[pos:pos + 32] == source[pos:pos + 32], (
                f"{name} H{row['start'] + i} {field}")


compare("*.semantic")
records = {}
heights = {}
for path in (old, new):
    projection = {}
    records[path] = {}
    for row in rows(path / "heights.csv"):
        if path == old and not args.compact_baseline:
            assert row["wire"] == row["canonical"]
        else:
            assert row["wire"] <= row["canonical"] - 177
        assert row["recordPermutations"] == (44 + row["canonical"]) // 136 + 1
        h = (row["sample"], row["mode"], row["height"])
        assert h not in projection
        records[path][h] = row
        projection[h] = (row["delivered"], row["canonical"], row["recordPermutations"])
    heights[path] = projection
assert heights[old] == heights[new]
fixed = "sample mode start end L Q R ssz blobs tx tail groups nonzero segments permutations".split()
data = {p.name: load(p) for p in [old, new]}
samples = {"short", "consensus", "validator", "rotation",
           "recovery", "evidence", "pair", "capacity"}
controls = {"boundary", "duplicate"}
for path in (old, new):
    batches = data[path.name]
    seen = set()
    for name, series in batches.items():
        r = series[0]
        assert len(series) == 5 and r["sample"] in samples | controls, name
        assert 1 <= r["start"] <= r["end"], name
        check_layout(path, name, r, records[path])
        check_steps(path, name, r)
        for h in range(r["start"], r["end"] + 1):
            entry = (r["sample"], r["mode"], h)
            assert entry not in seen, entry
            seen.add(entry)
    assert seen == set(heights[path])
    for mode in ("fixed", "builder", "plain"):
        group = [s[0] for s in batches.values() if s[0]["mode"] == mode]
        assert {r["sample"] for r in group} == samples | controls
        representative = [r for r in group if r["sample"] in samples]
        assert sum(r["heights"] for r in representative) == 95
        if mode == "fixed":
            assert len(representative) == 10

compare("*-fixed-*.fold")
compare("*-builder-*.fold")
for name, trial in data["old"].items():
    a = trial[0]
    if a["mode"] == "plain":
        # A different endpoint changes both initial accumulators.
        other = data["new"].get(name)
        if other and other[0]["end"] == a["end"]:
            assert (old / f"{name}.fold").read_bytes() == (new / f"{name}.fold").read_bytes(), name
    elif a["mode"] == "fixed":
        b = data["new"][name][0]
        assert a["end"] == b["end"] and a["R"] == b["R"]
        assert len(a["segments"].split(";")) == len(b["segments"].split(";")) == a["heights"]
        assert a["permutations"] == b["permutations"]
        if args.compact_baseline:
            # Fixed partitions of the same compact format have identical raw extents.
            assert b["Q"] == a["Q"], name
        elif a["sample"] in samples:
            assert b["L"] < a["L"], name


def builder_bytes(label):
    return sum(s[0]["L"] for s in data[label].values()
               if s[0]["mode"] == "builder" and s[0]["sample"] in samples)


if not args.compact_baseline:
    assert builder_bytes("new") < builder_bytes("old")

writer = csv.writer(sys.stdout, lineterminator="\n")
metrics = [k for k in next(iter(data["old"].values()))[0] if k not in fixed]
tail = ["collectNs", "waitNs", "recoverNs", "rustfullNs"]
writer.writerow(["codec", *fixed, *metrics, *("max_" + k for k in tail)])
for label, batches in data.items():
    def emit(series):
        writer.writerow([label, *[series[0][k] for k in fixed],
                         *[median(r[k] for r in series) for k in metrics],
                         *[max(r[k] for r in series) for k in tail]])
    for series in batches.values():
        emit(series)
    for mode in ["fixed", "builder", "plain"]:
        members = [s for s in batches.values() if s[0]["mode"] == mode
                    and s[0]["sample"] in samples]
        totals = []
        for trial in zip(*members, strict=True):
            row = {"mode": mode, "sample": "total", "start": "", "end": "", "segments": ""}
            for k in [*fixed, *metrics]:
                if k not in row:
                    row[k] = (max if k == "heapInUse" else sum)(r[k] for r in trial)
            totals.append(row)
        emit(totals)
