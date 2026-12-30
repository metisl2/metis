#!/usr/bin/env bash
set -euo pipefail

# Each independent replay must match, including when both use the same archive.
for name in publication_history replaceable_finality_evidence; do
  bash tools/nextest.sh run --locked -p metis-protocol --test consensus --no-tests=fail -- --exact "$name"
done
