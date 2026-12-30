#!/usr/bin/env bash
set -euo pipefail

# Keep the pressure flag out of the live relay tests in internal/noderun.
METIS_BID_PRESSURE=1 node tools/run-go-tests.mjs ./consensus TestBidUpdateCapacity
bash tools/executor/disk.sh

source tools/executor/static-store.sh
trap m7_stop_store EXIT
node tools/run-go-tests.mjs ./executor/publication \
  TestS3ConditionalDiscovery TestS3LiveDiscovery TestS3LiveRewind TestS3LiveRewindMissingPredecessor
