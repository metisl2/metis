#!/usr/bin/env bash
set -euo pipefail

source tools/executor/static-stores.sh
trap m7_stop_stores EXIT
M7_LOAD=1 go test -count=1 -v ./executor/publication -run "TestS3ConditionalDiscovery|TestIncrementalReplicas|TestS3LiveDiscovery"
