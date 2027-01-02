"""Measure the two checked-out implementations with identical test drivers."""

from contextlib import contextmanager
import gzip
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile


if not __debug__:
    raise SystemExit("Enable Python assertions to verify the measurements.")

HERE = Path(__file__).resolve().parent

def adapter_for(root):
    # Resolve the API once at compile time, including for the two pinned
    # historical revisions. The timed receiver uses one implementation.
    return "current" if (root / "genesis/published.go").exists() else "legacy"


@contextmanager
def go_driver(root, control=False):
    # Keep measurement-only tests invisible to concurrent package tests.
    adapter = adapter_for(root)
    files = {"da/measurement_test.go": HERE / "measurement_test.go.in",
             "da/measurement_adapter_test.go": HERE / (adapter + ".go.in")}
    if control:
        files["da/ssz_control_test.go"] = HERE / "ssz_control_test.go.in"
    with tempfile.TemporaryDirectory() as directory:
        retry = Path(directory) / "source_retries_test.go"
        source = (HERE / "source_retries_test.go.in").read_text()
        if adapter == "current":
            source = source.replace('\nimport (', '\nimport (\n\t"github.com/metisl2/metis/internal/testda"')
            source = source.replace("da.CollectionPolicy{", "da.CollectionPolicy{Opening: testda.PublishedOpening, ")
            source = source.replace(
                "src.next)",
                "func(ctx context.Context, h uint64) ([]byte, error) { "
                "return src.next(ctx, h, h == parent.H+1) })",
            )
        retry.write_text(source)
        files["internal/dabuilder/source_retries_test.go"] = retry
        overlay = Path(directory) / "overlay.json"
        overlay.write_text(json.dumps({"Replace": {k: str(v) for k, v in files.items()}}))
        yield ["go", "test", f"-overlay={overlay}"]


@contextmanager
def rust_driver(root):
    test = root / "crates/da-blob/tests/measurement.rs"
    with test.open("xb") as f:
        try:
            f.write((HERE / "measurement.rs.in").read_bytes())
            f.write((HERE / (adapter_for(root) + ".rs.in")).read_bytes())
            f.flush()
            yield ["cargo", "test", "--locked", "-p", "metis-da-blob", "--test", "measurement", "--no-run"]
        finally:
            test.unlink()


def local_records(directory):
    # mixedRecords and pairFixtureRecords read each checkout's own archives.
    # The remaining samples come from the shared VECTORS directory.
    with tarfile.open(directory / "consensus-history.tar.gz") as history:
        records = [history.extractfile(f"{h}.ssz").read() for h in range(1, 6)]
    with gzip.open(directory / "da/pair/source.ssz.gz") as pair:
        records.append(pair.read())
    return records


def compile_tests(root, dest):
    dest.mkdir(parents=True, exist_ok=False)
    with go_driver(root) as command:
        subprocess.run([*command, "-c", "-o", dest / "go.test", "./da"],
                       cwd=root, check=True)
        subprocess.run([*command, "-c", "-covermode=count", "-coverpkg=./protocol,./da",
                        "-o", dest / "counts.test", "./da"], cwd=root, check=True)
        subprocess.run([*command, "-c", "-covermode=count", "-coverpkg=./da",
                        "-o", dest / "retries.test", "./internal/dabuilder"], cwd=root, check=True)
    with rust_driver(root) as command:
        messages = subprocess.check_output([*command, "--release",
            # Both trees use the same local crate versions. Keep their artifacts separate.
            "--target-dir", root / "target",
            "--message-format=json-render-diagnostics",
        ], cwd=root)
        binary, = [m["executable"] for m in map(json.loads, messages.splitlines())
                   if m.get("executable") and m["target"]["name"] == "measurement"]
        shutil.copy(binary, dest / "rust.test")
        shutil.copy(vectors / "da/settlement-config.json", dest)


if sys.argv[1:2] == ["--check"]:
    root = HERE.parents[2]
    if sys.argv[2:] == ["go"]:
        with go_driver(root, control=True) as command:
            for package in ["./da", "./internal/dabuilder"]:
                subprocess.run([*command, "-c", "-o", os.devnull, package], cwd=root, check=True)
    elif sys.argv[2:] == ["rust"]:
        with rust_driver(root) as command:
            subprocess.run(command, cwd=root, check=True)
    else:
        raise SystemExit("usage: run.py --check {go,rust}")
    sys.exit(0)


old, new, output = (Path(arg).resolve() for arg in sys.argv[1:])
vectors = (new if adapter_for(new) == "current" else old) / "spec/testvectors"


if local_records(old / "spec/testvectors") != local_records(new / "spec/testvectors"):
    raise SystemExit("Signed histories differ. Use two revisions with the same ResultBody layout and signed inputs.")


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
