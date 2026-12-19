#!/usr/bin/env bash
# Compare identical Blob publication and development acceptance workloads on Osaka.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p build
work=$(mktemp -d "$PWD/build/da-coverage-benchmark.XXXXXX")
mkdir "$work/old" "$work/flat"
git archive 4b8b515684323448cdf81c91719d2c762cf3e6fe contracts | tar -x -C "$work/old"
mkdir "$work/flat/contracts"
cp contracts/foundry.toml "$work/flat/contracts/"
cp -R contracts/contracts "$work/flat/contracts/"
ln -s "$PWD/contracts/dependencies" "$work/old/contracts/dependencies"
ln -s "$PWD/contracts/dependencies" "$work/flat/contracts/dependencies"

# Keep the current bitmap and acceptance ABI in the flat-list comparison.
python3 - "$work/flat/contracts/contracts/l1/L1Settlement.sol" <<'PY'
from pathlib import Path
import sys

path = Path(sys.argv[1])
text = path.read_text()
range_check = '        authenticateBlobRange(manifest.blobHashesRoot, total, offset, count, rangeProof);'
root_check = 'blobRoot(hashes) != manifest.blobHashesRoot'
assert text.count(range_check) == 1 and text.count(root_check) == 1
path.write_text(text.replace(range_check, '''        if (rangeProof.length != total || keccak256(abi.encode(rangeProof)) != manifest.blobHashesRoot) {
            revert InvalidPublication();
        }
        for (uint256 i; i < count; ++i) {
            if (blobhash(i) != rangeProof[uint256(offset) + i]) revert InvalidPublication();
        }''').replace(root_check, 'keccak256(abi.encode(hashes)) != manifest.blobHashesRoot'))
PY

forge build --root contracts
forge build --root "$work/old/contracts" --skip test --skip script
forge build --root "$work/flat/contracts" --skip test --skip script

node --input-type=module - "$work/old/contracts/out" <<'JS'
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
const methods = (out) =>
  JSON.parse(readFileSync(out + "/L1Settlement.sol/L1Settlement.json")).methodIdentifiers;
const old = methods(process.argv[2]);
const active = new Set(Object.values(methods("contracts/out")));
for (const [signature, selector] of Object.entries(old)) {
  if (/^(publishBatch|publishDA|acceptRange)\(/.test(signature)) {
    assert(!active.has(selector), "retired selector " + signature);
  }
}
JS

anvil --port 0 --hardfork osaka > "$work/anvil.log" 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null || true; wait "$pid" || true' EXIT
until listen=$(sed -n 's/^Listening on //p' "$work/anvil.log") && [[ -n "$listen" ]]; do
  kill -0 "$pid"
  sleep 0.1
done
go run ./tools/da/benchcoverage "http://$listen" old "$work/old/contracts/out" | tee "$work/old.txt"
go run ./tools/da/benchcoverage "http://$listen" flat "$work/flat/contracts/out" | tee "$work/flat.txt"
go run ./tools/da/benchcoverage "http://$listen" merkle contracts/out | tee "$work/merkle.txt"
