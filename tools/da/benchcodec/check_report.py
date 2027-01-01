"""Exercise intermediate cross-version comparisons on a completed paired run."""

from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory


def check(path, modes, sample, column, field):
    # Shadow only the changed fold files. Leave the final Manifest and every
    # endpoint untouched, even when all three physical layouts agree.
    with TemporaryDirectory() as tmp:
        root = Path(tmp)
        (root / "old").symlink_to(path / "old", target_is_directory=True)
        new = root / "new"
        new.mkdir()
        names = {f"{sample}-{mode}-0.fold" for mode in modes}
        for source in (path / "new").iterdir():
            dest = new / source.name
            if source.name not in names:
                dest.symlink_to(source)
                continue
            names.remove(source.name)
            data = bytearray(source.read_bytes())
            size = source.with_suffix(".source").stat().st_size
            if size < 192:
                raise ValueError("the probe requires at least two heights")
            data[len(data) - size + column] ^= 1
            dest.write_bytes(data)
        if names:
            raise FileNotFoundError(sorted(names))
        result = subprocess.run(
            [sys.executable, Path(__file__).with_name("report.py"), root, *sys.argv[2:]],
            text=True, capture_output=True,
        )
        expected = f"{sample}-{modes[0]}-0 H1 {field}"
        if result.returncode == 0 or expected not in result.stderr:
            raise AssertionError(f"expected rejection at {expected}\n{result.stderr}")
        print("rejected", expected)


path = Path(sys.argv[1]).resolve()
for column, field in enumerate(("Replay", "Auth", "BlockID")):
    check(path, ["fixed", "builder", "plain"], "short", 32 * column, field)
    # The original SSZ and compact carriers have different NONE endpoints here.
    check(path, ["plain"], "capacity", 32 * column, field)
