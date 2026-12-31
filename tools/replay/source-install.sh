#!/usr/bin/env bash
set -euo pipefail

node tools/run-go-tests.mjs ./node "$@" TestSourceInstallRecovery \
  --require-subtest=gossip_receipt_before_observation --require-subtest=received_source
