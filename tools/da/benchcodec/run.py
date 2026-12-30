"""Measure the two checked-out implementations with identical test drivers."""

import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys


if not __debug__:
    raise SystemExit("Enable Python assertions to verify the measurements.")

HERE = Path(__file__).resolve().parent
old, new, output = (Path(arg).resolve() for arg in sys.argv[1:])
vectors = old / "spec/testvectors"


def compile_tests(root, dest):
    dest.mkdir(parents=True, exist_ok=False)
    go = root / "da/measurement_test.go"
    rust = root / "crates/da-blob/tests/measurement.rs"
    retries = root / "internal/dabuilder/source_retries_test.go"
    created = []
    try:
        for path in (go, rust, retries):
            with path.open("xb") as f:
                created.append(path)
                f.write((HERE / (path.name + ".in")).read_bytes())
        subprocess.run(["go", "test", "-c", "-o", dest / "go.test", "./da"],
                       cwd=root, check=True)
        subprocess.run(["go", "test", "-c", "-covermode=count", "-coverpkg=./protocol,./da",
                        "-o", dest / "counts.test", "./da"], cwd=root, check=True)
        subprocess.run(["go", "test", "-c", "-covermode=count", "-coverpkg=./da",
                        "-o", dest / "retries.test", "./internal/dabuilder"], cwd=root, check=True)
        messages = subprocess.check_output([
            "cargo", "test", "--release", "--locked", "-p", "metis-da-blob",
            "--test", "measurement", "--no-run", "--message-format=json",
        ], cwd=root)
        binary, = [m["executable"] for m in map(json.loads, messages.splitlines())
                   if m.get("executable") and m["target"]["name"] == "measurement"]
        shutil.copy(binary, dest / "rust.test")
        shutil.copy(vectors / "da/settlement-config.json", dest)
    finally:
        for path in created:
            path.unlink()


for label, root in [("old", old), ("new", new)]:
    compile_tests(root, output / label)

for language, binary, args in [
    ("go", "go", ["-test.run=^TestMeasureCodec$", "-test.count=6", "-test.v"]),
    ("rust", "rust", ["--exact", "measure_codec"]),
    ("counts", "counts", ["-test.run=^TestRecoveryWork$", "-test.v"]),
    ("idle", "counts", ["-test.run=^TestCollectionCursorReads$", "-test.v"]),
    ("retries", "retries", ["-test.run=^TestCollectionSourceRetries$", "-test.v"]),
    ("compression", "go", ["-test.run=^TestRecompression$", "-test.count=6", "-test.v"]),
]:
    for label, root in [("old", old), ("new", new)]:
        dest = output / label
        profile = dest / ("calls.out" if language == "counts" else f"{language}.out")
        flags = [f"-test.coverprofile={profile}"] if binary in ("counts", "retries") else []
        with (dest / (language + ".log")).open("w") as log:
            subprocess.run(["/usr/bin/time", "-l" if sys.platform == "darwin" else "-v",
                            dest / (binary + ".test"), *args, *flags],
                           cwd=root / "da", check=True, stdout=log, stderr=subprocess.STDOUT,
                           env=dict(os.environ, OUTPUT=str(dest), VECTORS=str(vectors)))
        if language == "go":
            shutil.copy(dest / "go-5.csv", dest / "measure.csv")
        if language in ("idle", "retries"):
            source = (root / "da/segments.go").read_text().splitlines()
            for method, expected in [("append", 5), ("seal", 1)]:
                (line,) = [i + 2 for i, s in enumerate(source)
                           if re.match(rf"func \(\w+ \*segmentEncoder\) {method}\(", s)]
                (count,) = [int(s.split()[-1]) for s in profile.read_text().splitlines()
                            if f"/da/segments.go:{line}." in s.split()[0]]
                assert count == expected, (label, method, count)
                print(label, language, method, count)


# Only the signed inputs and the opposite partition are needed here. Neither
# binary reads the other build's Blob codec or computes physical IDs for it.
for label, other, root in [("old", "new", old), ("new", "old", new)]:
    subprocess.run([output / label / "go.test", "-test.run=^TestSourceFolds$", "-test.v"],
                   cwd=root / "da", check=True,
                   env=dict(os.environ, OUTPUT=str(output / other), VECTORS=str(vectors)))
    subprocess.run([output / other / "rust.test", "--exact", "check_source_folds", "--nocapture"],
                   cwd=root, check=True, env=dict(os.environ, OUTPUT=str(output / other)))
