"""Generate a Go overlay for the H5 access experiment, or tabulate its logs."""

from collections import Counter
import csv
import json
from pathlib import Path
import sys


def overlay(output):
    output.mkdir(parents=True, exist_ok=True)
    files = {}

    def insert(name, marker, statement):
        source = Path(name).resolve()
        target = output.resolve() / source.name
        lines = files.setdefault(str(source), source.read_text().splitlines())
        index, = [i for i, line in enumerate(lines) if marker in line]
        lines.insert(index + 1, statement)
        target.write_text("\n".join(lines) + "\n")

    # The fixture stops at H5. Only the low byte of a Replay key is needed.
    insert("storage/journal.go", "func ReadRequired(",
           'if len(key)==15 && string(key[:7])=="replay/" { println("event:row", key[14]) }')
    insert("storage/archive.go", "NewIterator([]byte(recordPrefix), binary.BigEndian.AppendUint64(nil, after+1))",
           'println("event:walk", after, through)')
    insert("da/manifest.go", "func SummarizeReplayRange(", 'println("event:batch", start, end)')
    insert("node/finalized_replay.go", "func (n *workingState) verifyStoredTransition(", 'println("event:execute", height)')
    insert("node/finalized_replay.go", "func (n *workingState) proofJournal(", 'println("event:proof")')
    insert("node/signature_range.go", "func readFinalizedCertificate(", 'println("event:certificate")')
    insert("internal/l1sync/sync.go", "opening, err := s.opening(record.Range)", 'println("event:opening", height)')
    insert("l1source/anchor.go", "func Authenticate(", 'println("event:finality")')
    insert("internal/publication/route.go", "func (r Route) VerifyRegistration(", 'println("event:registration")')
    insert("l1source/checkpoint/accepted.go", "func (a Anchor) VerifyAccepted(", 'println("event:accepted")')
    insert("chainview/source.go", "func (n *View) InstalledPublication(", 'println("event:parent")')
    # The stream resolves a parent directly only on startup, discontinuity
    # or fallback. Keep counting those independent lookups across revisions.
    if Path("node/transition_stream.go").is_file():
        insert("node/transition_stream.go", "head, err = v.Records().InstalledHeadAt(h)", 'println("event:parent")')
    # Count entry to the DA restore path regardless of the result.
    insert("internal/l1sync/da_index.go", "func (s *Sync) restoreDA()", 'println("event:da")')
    insert("node/startup_bench_test.go", "b.ResetTimer()", 'println("begin", b.Name())')
    insert("node/startup_bench_test.go", "b.StopTimer()", 'println("finish", b.Name())')
    paths = {name: str(output.resolve() / Path(name).name) for name in files}
    (output / "overlay.json").write_text(json.dumps({"Replace": paths}))


def counts(paths):
    writer = csv.writer(sys.stdout, lineterminator="\n")
    fields = ["walk", "row", "certificate", "proof", "batch", "execute", "opening", "da"]
    paths = list(paths)
    if all(path.name == "stream.log" for path in paths):
        fields = ["row", "certificate", "batch", "finality", "registration", "accepted", "parent"]
    writer.writerow(["phase", "case", *fields, "replay_heights"])
    for path in paths:
        current = None
        seen = set()
        start, end = (("startup sample begin ", "startup sample end ") if path.name == "l1.log"
                      else ("begin ", "finish "))
        for line in path.read_text().splitlines():
            if line.startswith(start):
                assert not current
                current = line.split()[-1]
                events, heights = Counter(), []
            elif line.startswith(end):
                assert current == line.split()[-1] and current not in seen
                seen.add(current)
                writer.writerow([path.parent.name, current.removeprefix("BenchmarkStartup"),
                                 *(events[f] for f in fields), " ".join(heights)])
                current = None
            elif current and line.startswith("event:"):
                event, *args = line[6:].split()
                events[event] += 1
                if event == "row":
                    heights.append(args[0])
        assert not current and len(seen) == {"l1.log": 4, "out.log": 30, "stream.log": 8}[path.name]


if __name__ == "__main__":
    if sys.argv[1] == "overlay":
        overlay(Path(sys.argv[2]))
    else:
        counts(map(Path, sys.argv[1:]))
