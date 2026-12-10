#!/usr/bin/env bash
set -euo pipefail

bash tools/replay/archive.sh consensus
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/produced"
METIS_MIXED_HISTORY="$work/produced" go test -count=1 ./node -run '^Test(MixedHistory|SuccessiveRecoveryRounds)$'
for entry in 5.candidate-header.rlp round-2-normal.ssz; do
  tar -xOf spec/testvectors/consensus-history.tar.gz "$entry" | cmp - "$work/produced/$entry"
done
go run ./cmd/metis-replay files --network spec/genesis --history "$work/produced" --datadir "$work/replay" --count 5 --expected-head spec/testvectors/consensus-head.json
go test -count=1 -timeout=20m ./genesis ./execution ./consensus ./node ./rpc
cargo test --locked -p metis-protocol --test consensus --test genesis_state
