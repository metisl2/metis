#!/usr/bin/env bash
set -euo pipefail

source tools/executor/static-store.sh
trap m7_stop_store EXIT
M7_LOAD=1 go test -count=1 -v ./executor/publication -run "TestS3ConditionalDiscovery|TestIncrementalPublication|TestS3LiveDiscovery|TestS3LiveRewind"
