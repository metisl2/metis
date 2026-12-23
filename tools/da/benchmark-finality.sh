#!/usr/bin/env bash
# Count calls at the pinned geth Pebble boundary without modifying the module cache.
set -euo pipefail
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp go.mod "$work/measure.mod"
cp go.sum "$work/measure.sum"
geth=$(go list -mod=readonly -f '{{.Module.Dir}}' github.com/ethereum/go-ethereum/ethdb/pebble)
cp -R "$geth" "$work/geth"
chmod -R u+w "$work/geth"
go mod edit -modfile="$work/measure.mod" -replace=github.com/ethereum/go-ethereum="$work/geth"
python3 - "$work" <<'PY'
import json
import re
import sys
from pathlib import Path

work = Path(sys.argv[1])
db = work / "geth/ethdb/pebble/pebble.go"
source = db.read_text()
for receiver, methods, counter in [
    ("d *Database", ["Get", "Has"], "Reads"),
    ("d *Database", ["Put", "Delete", "DeleteRange"], "Writes"),
    ("b *batch", ["Put", "Delete", "DeleteRange", "Write"], "Writes"),
]:
    for method in methods:
        signature = re.escape(f"func ({receiver}) {method}(")
        source, n = re.subn(rf"(?m)^{signature}.*\{{$", rf"\g<0>\n\tMetis{counter}.Add(1)", source)
        if n != 1:
            raise SystemExit(f"check instrumentation for {receiver}.{method}")
db.write_text(source + "\nvar MetisReads, MetisWrites atomic.Uint64\n")
overlay = {str(Path("node/finality_cost_test.go").resolve()):
           str(Path("tools/da/finality_cost_test.go.in").resolve())}
(work / "overlay.json").write_text(json.dumps({"Replace": overlay}))
PY
go test -modfile="$work/measure.mod" -mod=readonly -overlay="$work/overlay.json" \
  -count=1 -v ./node -run '^TestFinalityProjectionCost$'
