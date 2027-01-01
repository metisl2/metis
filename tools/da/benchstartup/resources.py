"""Sample a running macOS Go test process between verbose benchmark markers."""

import csv
import ctypes
from pathlib import Path
import sys
import time


def sample(log, pid):
    # Darwin RUSAGE_INFO_V2, UUID followed by 18 uint64 fields.
    usage = ctypes.CDLL("/usr/lib/libproc.dylib", use_errno=True).proc_pid_rusage
    usage.argtypes = [ctypes.c_int, ctypes.c_int, ctypes.c_void_p]
    buf = (ctypes.c_uint64 * 20)()
    filename = log.with_name(log.stem + "-resources.csv")
    with log.open() as bench, filename.open("x") as output:
        out = csv.writer(output)
        out.writerow(["case", "samples", "bracket_ms", "before_RSS_B", "peak_RSS_B",
                      "peak_footprint_B", "disk_reads_B", "disk_writes_B"])
        current = None
        while not usage(pid, 2, ctypes.byref(buf)):
            rss, footprint, reads, writes = buf[8], buf[9], buf[18], buf[19]
            if current:
                count += 1
                peak, resident = max(peak, rss), max(resident, footprint)
            for line in bench:
                if line.startswith("startup sample begin "):
                    assert current is None
                    current = line.split()[-1]
                    start, count = time.monotonic(), 1
                    initial, peak, resident = rss, rss, footprint
                    read_start, write_start = reads, writes
                elif line.startswith("startup sample end "):
                    assert current == line.split()[-1]
                    out.writerow([current, count, round((time.monotonic() - start) * 1000, 2),
                                  initial, peak, resident, reads - read_start, writes - write_start])
                    output.flush()
                    current = None
            time.sleep(0.001)
        if current:
            raise RuntimeError(f"sample interrupted for {current}")


if __name__ == "__main__":
    sample(Path(sys.argv[1]), int(sys.argv[2]))
