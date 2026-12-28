"""Check the paired runs, then print per-Batch and per-workload measurements."""

import csv
from pathlib import Path
from statistics import median
import sys


root = Path(sys.argv[1])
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


compare("*.semantic")
# Native records and signatures remain identical. Invalid projections change
# the rolling replay commitment from the first such height onward.
heights = {}
for path in (old, new):
    projection = {}
    for row in rows(path / "heights.csv"):
        assert row["wire"] == row["canonical"] if path == old else row["wire"] <= row["canonical"] - 177
        assert row["recordPermutations"] == (44 + row["canonical"]) // 136 + 1
        h = (row["sample"], row["mode"], row["height"])
        assert h not in projection
        projection[h] = (row["delivered"], row["canonical"], row["recordPermutations"])
    heights[path] = projection
assert heights[old].keys() == heights[new].keys()
for h, (delivered, size, _) in heights[old].items():
    other, public, _ = heights[new][h]
    assert other == delivered and public <= size
    if public != size:
        assert size - public <= delivered and (public + delivered - size) % 74 == 0
fixed = "sample mode start end L Q R ssz blobs tx tail groups nonzero segments permutations".split()
data = {p.name: load(p) for p in [old, new]}
for name, trial in data["old"].items():
    a = trial[0]
    other = data["new"].get(name)
    if other and other[0]["end"] == a["end"]:
        x, y = [(p / f"{name}.fold").read_bytes() for p in (old, new)]
        assert len(x) == len(y) and x[:-96*a["heights"]] == y[:-96*a["heights"]]
        changed = False
        for index in range(a["heights"]):
            h = (a["sample"], a["mode"], a["start"] + index)
            changed |= heights[old][h][1] != heights[new][h][1]
            at = len(x) - 96 * (a["heights"] - index)
            assert x[at+32:at+96] == y[at+32:at+96], h
            assert (x[at:at+32] != y[at:at+32]) == changed, h
    if a["mode"] == "fixed":
        b = data["new"][name][0]
        assert a["end"] == b["end"] and a["R"] == b["R"]
        assert len(a["segments"].split(";")) == len(b["segments"].split(";")) == a["heights"]
        assert a["permutations"] >= b["permutations"]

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
                    and s[0]["sample"] not in {"boundary", "duplicate"}]
        totals = []
        for trial in zip(*members, strict=True):
            row = {"mode": mode, "sample": "total", "start": "", "end": "", "segments": ""}
            for k in [*fixed, *metrics]:
                if k not in row:
                    row[k] = (max if k == "heapInUse" else sum)(r[k] for r in trial)
            totals.append(row)
        emit(totals)
