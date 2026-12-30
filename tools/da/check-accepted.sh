#!/usr/bin/env bash
set -euo pipefail

METIS_ACCEPTED_ARCHIVE="${1:?expected settlement directory}" \
  node tools/run-go-tests.mjs ./l1source/checkpoint TestAcceptedEvidenceIdentity \
    --require-subtest=valid --require-subtest=instance --require-subtest=network \
    --require-subtest=address --require-subtest=proxy --require-subtest=slot \
    --require-subtest=layout_word_missing --require-subtest=accepted_id --require-subtest=checkpoint
