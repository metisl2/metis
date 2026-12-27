"""Measure the two checked-out implementations with identical test drivers."""

from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys


HERE = Path(__file__).resolve().parent


@contextmanager
def measurement_sources(root, adapter, language=None):
    go = root / "da/measurement_test.go"
    helpers = root / "da/measurement_adapter_test.go"
    rust = root / "crates/da-blob/tests/measurement.rs"
    created = []
    try:
        for lang, path, templates in [
            ("go", go, ["measurement_test.go.in"]),
            ("go", helpers, [adapter + ".go.in"]),
            ("rust", rust, ["measurement.rs.in", adapter + ".rs.in"]),
        ]:
            if language and language != lang:
                continue
            with path.open("xb") as f:
                created.append(path)
                for template in templates:
                    f.write((HERE / template).read_bytes())
        yield
    finally:
        for path in created:
            path.unlink()


def compile_tests(root, dest, adapter):
    dest.mkdir(parents=True, exist_ok=False)
    with measurement_sources(root, adapter):
        subprocess.run(["go", "test", "-c", "-o", dest / "go.test", "./da"],
                       cwd=root, check=True)
        subprocess.run(["go", "test", "-c", "-covermode=count", "-coverpkg=./protocol,./da",
                        "-o", dest / "counts.test", "./da"], cwd=root, check=True)
        messages = subprocess.check_output([
            "cargo", "test", "--release", "--locked", "-p", "metis-da-blob",
            # Both trees use the same local crate versions. Keep their artifacts separate.
            "--target-dir", root / "target", "--test", "measurement", "--no-run",
            "--message-format=json-render-diagnostics",
        ], cwd=root)
        binary, = [m["executable"] for m in map(json.loads, messages.splitlines())
                   if m.get("executable") and m["target"]["name"] == "measurement"]
        shutil.copy(binary, dest / "rust.test")
        shutil.copy(vectors / "da/settlement-config.json", dest)


if sys.argv[1:2] == ["--check"]:
    commands = {
        "go": ["go", "test", "-c", "-o", os.devnull, "./da"],
        "rust": ["cargo", "test", "--locked", "-p", "metis-da-blob",
                 "--test", "measurement", "--no-run"],
    }
    if len(sys.argv) != 3 or sys.argv[2] not in commands:
        raise SystemExit("usage: run.py --check {go,rust}")
    root = HERE.parents[2]
    with measurement_sources(root, "current", sys.argv[2]):
        subprocess.run(commands[sys.argv[2]], cwd=root, check=True)
    sys.exit(0)


old, new, output = (Path(arg).resolve() for arg in sys.argv[1:])
# Use one signed history in both checkouts. The current capacity fixture
# also has independently replayed parent openings for the receiver.
vectors = new / "spec/testvectors"
compile_tests(old, output / "old", "legacy")
compile_tests(new, output / "new", "current")

for language, binary, args in [
    ("go", "go", ["-test.run=^TestMeasureCodec$", "-test.count=6", "-test.v"]),
    ("rust", "rust", ["--exact", "measure_codec"]),
    ("counts", "counts", ["-test.run=^TestRecoveryWork$", "-test.v"]),
    ("idle", "counts", ["-test.run=^TestCollectionPolls$", "-test.v"]),
    ("compression", "go", ["-test.run=^TestRecompression$", "-test.count=6", "-test.v"]),
]:
    for label, root in [("old", old), ("new", new)]:
        dest = output / label
        profile = dest / ("idle.out" if language == "idle" else "calls.out")
        flags = [f"-test.coverprofile={profile}"] if binary == "counts" else []
        with (dest / (language + ".log")).open("w") as log:
            subprocess.run(["/usr/bin/time", "-l" if sys.platform == "darwin" else "-v",
                            dest / (binary + ".test"), *args, *flags],
                           cwd=root / "da", check=True, stdout=log, stderr=subprocess.STDOUT,
                           env=dict(os.environ, OUTPUT=str(dest), VECTORS=str(vectors)))
        if language == "go":
            shutil.copy(dest / "go-5.csv", dest / "measure.csv")
        if language == "idle":
            source = (root / "da/segments.go").read_text().splitlines()
            for method, expected in [("append", 5), ("seal", 1)]:
                (line,) = [i + 2 for i, s in enumerate(source)
                           if re.match(rf"func \(\w+ \*segmentEncoder\) {method}\(", s)]
                (count,) = [int(s.split()[-1]) for s in profile.read_text().splitlines()
                            if f"/da/segments.go:{line}." in s.split()[0]]
                assert count == expected, (label, method, count)
                print(label, method, count)
