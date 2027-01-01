"""Compare indexed Go receivers on the saved compressed Builder carriers."""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

here = Path(__file__).resolve().parent
baseline, candidate, output = (Path(arg).resolve() for arg in sys.argv[1:])
for label, root, data, benchmark in [
    ("SSZ baseline", baseline, "old", "IndexedRecovery"),
    ("SSZ with reuse", candidate, "old", "SSZControl"),
    ("compact", candidate, "new", "IndexedRecovery"),
]:
    adapter = "current" if (root / "genesis/published.go").exists() else "legacy"
    files = ["measurement_test.go"]
    if benchmark == "SSZControl":
        files.append("ssz_control_test.go")
    with tempfile.TemporaryDirectory() as directory:
        overlay = Path(directory) / "overlay.json"
        overlay.write_text(json.dumps({
            "Replace": {f"da/{name}": str(here / (name + ".in")) for name in files} |
                       {"da/measurement_adapter_test.go": str(here / (adapter + ".go.in"))}
        }))
        print(label, flush=True)
        subprocess.run([
            "go", "test", f"-overlay={overlay}", "-run=^$", f"-bench=^Benchmark{benchmark}$",
            "-benchmem", "-benchtime=1x", "-count=5", "./da",
        ], cwd=root, env=dict(os.environ, OUTPUT=str(output / data)), check=True)
