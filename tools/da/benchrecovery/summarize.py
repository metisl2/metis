"""Summarize paired recovery samples and verify the measured archive reads."""

import sys
from pathlib import Path
from statistics import median

directory = Path(sys.argv[1])
samples, coverage_iterations, archive_iterations = map(int, sys.argv[2:])
iterations = {"coverage": coverage_iterations, "archive": archive_iterations}
sizes = (1, 9, 128, 129, 133)
print("Blobs\tPath\tOld CPU us\tNew CPU us\tOld S3 GET\tNew S3 GET\tOld S3 bytes\tNew S3 bytes")

results = {}
for variant in ("old", "current"):
    for line in (directory / f"{variant}.txt").read_text().splitlines():
        parts = line.split()
        if not parts or not parts[0].startswith("BenchmarkDARecovery/"):
            continue
        name, count, *values = parts
        _, n, path = name.split("/")
        assert int(count) == iterations[path], line
        metrics = {unit: float(value) for value, unit in zip(values[::2], values[1::2])}
        results.setdefault((variant, int(n), path), []).append(metrics)

for n in sizes:
    for path in ("coverage", "archive"):
        old, new = (results[version, n, path] for version in ("old", "current"))
        assert len(old) == len(new) == samples, (n, path)
        old_gets = new_gets = old_bytes = new_bytes = "-"
        if path == "archive":
            for metrics in old:
                assert metrics["S3-GET/op"] == n + 1 and metrics["S3-B/op"] == n * 131072 + 320
            for metrics in new:
                assert metrics["S3-GET/op"] == n and metrics["S3-B/op"] == n * 131072
            old_gets, new_gets = n + 1, n
            old_bytes, new_bytes = n * 131072 + 320, n * 131072
        old_cpu, new_cpu = (median(m["CPU-us/op"] for m in group) for group in (old, new))
        print(f"{n}\t{path}\t{old_cpu:.2f}\t{new_cpu:.2f}\t{old_gets}\t{new_gets}\t{old_bytes}\t{new_bytes}")
