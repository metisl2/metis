"""Join each verbose Go run with its resource samples and report medians."""

from collections import defaultdict
import csv
from pathlib import Path
import re
from statistics import median
import sys


METRICS = {
    "wall_ms": ("ns/op", 1e-6),
    "cpu_ms": ("cpu-ms/op", 1),
    "allocated_bytes": ("B/op", 1),
    "allocations": ("allocs/op", 1),
    "cl_misses": ("cl-misses/op", 1),
    "index_misses": ("index-misses/op", 1),
    "process_peak_MiB": ("process-peak-MiB", 1),
    "sampled_peak_RSS_bytes": ("peak_RSS_B", 1),
    "disk_read_bytes": ("disk_reads_B", 1),
    "disk_write_bytes": ("disk_writes_B", 1),
    "samples": ("samples", 1),
    "settlement_ms": ("settlement-ns/op", 1e-6),
    "da_ms": ("da-ns/op", 1e-6),
}


def cases(log):
    results = defaultdict(list)
    resources = defaultdict(list)
    with log.with_name(log.stem + "-resources.csv").open() as file:
        for row in csv.DictReader(file):
            resources[row.pop("case")].append(row)
    for line in log.read_text().splitlines():
        match = re.search(r"(BenchmarkStartup\S+)-\d+\s+1\s+(.+ns/op.+)", line)
        if match:
            fields = match[2].split()
            results[match[1]].append(dict(zip(fields[1::2], fields[::2], strict=True)))
    if not results or results.keys() != resources.keys():
        raise ValueError(f"missing or unmatched cases in {log}")
    for case, runs in results.items():
        expected = 1 if case.startswith("BenchmarkStartupPrefix") else 5
        if len(runs) != expected:
            raise ValueError(f"incomplete measurements for {case}")
        for timing, sample in zip(runs, resources[case], strict=True):
            timing.update(sample)
        row = [log.stem, case.removeprefix("BenchmarkStartup"), len(runs)]
        for key, scale in METRICS.values():
            if key not in runs[0]:
                row.append("")
                continue
            value = round(median(float(run[key]) for run in runs) * scale, 5)
            row.append(int(value) if value.is_integer() else value)
        yield row


if __name__ == "__main__":
    writer = csv.writer(sys.stdout, lineterminator="\n")
    writer.writerow(["phase", "case", "runs", *METRICS])
    for path in sys.argv[1:]:
        writer.writerows(cases(Path(path)))
