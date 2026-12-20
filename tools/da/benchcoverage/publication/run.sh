#!/usr/bin/env bash
# Build both snapshots with the same compiler settings and independent fork state.
set -euo pipefail
cd "$(dirname "$0")/../../../.."
script="$PWD/tools/da/benchcoverage/publication"
mkdir -p build
work=${1:-$(mktemp -d "$PWD/build/publication.XXXXXX")}
echo "Publication evidence in $work"
mkdir -p "$work"/{A,C,receipts,batches}
work=$(cd "$work" && pwd)
if [[ ! -f "$work/batches/256.json" ]]; then
  METIS_PUBLICATION_INPUTS="$work/batches" go test -count=1 -timeout 45m -run '^TestPublicationGasInputs$' ./node
fi
git archive b46aa673038bb7e3e031845d9f598170b6c24a23 contracts/contracts contracts/foundry.toml | tar xf - -C "$work/A"
mkdir -p "$work/C/contracts"
cp -R contracts/contracts contracts/foundry.toml "$work/C/contracts/"
go build -o "$work/compare" ./tools/da/benchcoverage/publication
for scheme in A C; do
  root="$work/$scheme/contracts"
  [[ -L "$root/dependencies" ]] || ln -s "$PWD/contracts/dependencies" "$root/dependencies"
  cat > "$root/contracts/PublicationFixture.sol" <<'SOL'
// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;
import {TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
contract PublicationFixture { function historyVersion() external pure returns (uint32) { return 1; } }
SOL
  for fork in osaka amsterdam; do
    forge build "$root/contracts/l1/L1Settlement.sol" "$root/contracts/PublicationFixture.sol" --root "$root" --evm-version "$fork" --out "$root/$fork" --skip test --skip script --no-lint
  done
done
cd "$work"
pids=()
urls=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT
for fork in osaka amsterdam; do
  anvil --accounts 0 --host 127.0.0.1 --port 0 --hardfork "$fork" --gas-limit 60000000 --prune-history 64 > "$fork.log" 2>&1 &
  pid=$!
  pids+=("$pid")
  until listen=$(sed -n 's/^Listening on //p' "$fork.log") && [[ -n "$listen" ]]; do
    kill -0 "$pid"
    sleep 0.1
  done
  urls+=("http://$listen")
done
./compare "${urls[@]}" | tee publication.txt
python3 "$script/summarize.py"
