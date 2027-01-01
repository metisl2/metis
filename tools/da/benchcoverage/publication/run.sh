#!/usr/bin/env bash
# Build both snapshots with the same compiler settings and independent fork state.
set -euo pipefail
cd "$(dirname "$0")/../../../.."
script="$PWD/tools/da/benchcoverage/publication"
mkdir -p build
work=${1:-$(mktemp -d "$PWD/build/publication.XXXXXX")}
echo "Publication evidence in $work"
mkdir -p "$work/batches"
work=$(cd "$work" && pwd)
if [[ -z $(ls -A "$work/batches") ]]; then
  METIS_PUBLICATION_INPUTS="$work/batches" node tools/run-go-tests.mjs ./node -timeout=45m TestPublicationGasInputs
fi
(cd "$work" && node "$script/summarize.mjs" --inputs)
mkdir "$work"/{A,C,receipts}
base=85ea9050772c55380c3045caeab86d2e68bde9d1
sources=(go.mod go.sum contracts/contracts contracts/foundry.toml)
git archive "$base" "${sources[@]}" da protocol | tar xf - -C "$work/A"
# Follow the current carrier's local dependencies, including embedded specs.
# Record the same sources in the input tree that we copy into the build.
go list -deps -f '{{if and .Module .Module.Main}}{{.Dir}}{{end}}' ./da > "$work/packages"
while IFS= read -r dir; do
  sources+=("${dir#"$PWD"/}")
done < "$work/packages"
tar cf - "${sources[@]}" | tar xf - -C "$work/C"
cp "$script/adapter_legacy.go.in" "$work/A/adapter.go"
cp "$script/adapter.go" "$work/C/adapter.go"
inputs=("${sources[@]}" tools/da/benchcoverage/publication tools/da/{benchmark-stats,blob-packing}.mjs tools/run-go-tests.mjs)
{
  echo "A $base"
  echo "C checkout $(git rev-parse HEAD)"
  # Identify the inputs even when the working tree contains uncommitted changes.
  (
    export GIT_INDEX_FILE="$work/source-index"
    git read-tree --empty
    git add -- "${inputs[@]}"
    echo "C input tree $(git write-tree)"
  )
  git status --short -- "${inputs[@]}"
  shasum -a 256 da/compact.go da/blob_tree.go contracts/contracts/l1/{BlobCoverage,L1Settlement}.sol "$script/main.go" "$script/adapter.go" "$script/adapter_legacy.go.in"
  forge --version
  go version
  node -p '"Node.js " + process.version'
} | tee "$work/build.txt"
for scheme in A C; do
  cp "$script/main.go" "$work/$scheme/"
  (cd "$work/$scheme" && go build -o compare main.go adapter.go)
  root="$work/$scheme/contracts"
  ln -s "$PWD/contracts/dependencies" "$root/dependencies"
  cat > "$root/contracts/PublicationFixture.sol" <<'SOL'
// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
contract PublicationFixture { function historyVersion() external pure returns (uint32) { return 1; } }
SOL
  forge build "$root/contracts/l1/L1Settlement.sol" "$root/contracts/PublicationFixture.sol" --root "$root" --evm-version amsterdam --out "$root/amsterdam" --skip test --skip script --no-lint
done
cd "$work"
anvil --accounts 0 --host 127.0.0.1 --port 0 --hardfork amsterdam --gas-limit 60000000 --prune-history 64 > amsterdam.log 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null || true' EXIT
until listen=$(sed -n 's/^Listening on //p' amsterdam.log) && [[ -n "$listen" ]]; do
  kill -0 "$pid"
  sleep 0.1
done
BENCH_PUBLISHER=$(openssl rand -hex 32)
BENCH_OTHER=$(openssl rand -hex 32)
export BENCH_PUBLISHER BENCH_OTHER
for scheme in C A; do
  "$scheme/compare" "$scheme" "http://$listen" | tee "$scheme/publication.txt"
done
node "$script/summarize.mjs"
