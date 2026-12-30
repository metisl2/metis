#!/usr/bin/env bash
set -euo pipefail

# Keep the pressure flag out of the live relay tests in internal/noderun.
METIS_BID_PRESSURE=1 node tools/run-go-tests.mjs ./consensus TestBidUpdateCapacity
bash tools/executor/disk.sh

bash tools/executor/storage.sh --fixtures
