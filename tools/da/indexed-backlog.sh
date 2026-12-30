#!/usr/bin/env bash
# Count complete decoder calls, including any made outside WalkCovered.
set -euo pipefail
cd "$(dirname "$0")/../.."
mkdir -p build
bin="$PWD/build/da-backlog.test"
profile="$PWD/build/da-backlog.cover"
go test -c -covermode=count -coverpkg=./da -o "$bin" ./internal/dabuilder
timing=(-v)
if [[ $(uname) == Darwin ]]; then timing=(-l); fi
(cd internal/dabuilder && METIS_DA_BACKLOG=1 node ../../tools/run-go-tests.mjs TestPreparedBacklog -- \
  /usr/bin/time "${timing[@]}" "$bin" -test.coverprofile="$profile")
# The first basic block of each function counts entries, including failed calls.
calls() {
  local line
  line=$(grep -nE "^func (\\(a \\*Archive\\) )?$2\\(" "da/$1.go" | cut -d: -f1)
  awk -v pattern="/da/$1.go:$((line+1))." 'index($1,pattern) {print $3; found=1} END {exit !found}' "$profile"
}
freeze=$(calls archive freeze)
walk=$(calls archive verifyFrozen)
total=$(calls manifest RecoverBatchWithKeys)
echo "freeze=$freeze verified=$walk full_recoveries=$total"
[[ $freeze == 1000 && $walk == 2000 && $total == 3000 ]]
