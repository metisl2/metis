#!/usr/bin/env bash
set -euo pipefail

node tools/run-go-tests.mjs ./signer -race TestInterruptedBid --require-subtest={zero,positive}
node tools/run-go-tests.mjs ./node -race TestInterruptedCommit \
  --require-subtest={canonical,body,receipts,access-list,tip} \
  --require-subtest={opened,bid,bid-intake,selected,intent,signed,signature} \
  --require-subtest={prepare,trie,execution,consensus,published}
node tools/run-go-tests.mjs ./node -race TestInterruptedConsensusOnlyInstall \
  --require-subtest={2,3,5}/{prepare,consensus,published}
node tools/run-go-tests.mjs ./node -race TestInterruptedRecovery \
  --require-subtest={intent,signed,signature}
bash tools/replay/source-install.sh -race
node tools/run-go-tests.mjs ./node -race TestPreparedDeliveryRestart TestRecoveryConflictsWithDurableJudgment \
  TestCommonHeadRPCVisibility TestConcurrentCommonHeadRPC
node tools/run-go-tests.mjs ./internal/noderun -race TestCrossNetworkHistory TestPublicHistorySources
