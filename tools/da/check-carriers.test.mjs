import assert from "node:assert/strict";
import test from "node:test";
import { numberToHex, encodeEventTopics } from "viem";
import { publishedEvent } from "./publication-events.mjs";
import { blobHashRoot } from "./blob-coverage.mjs";
import { encodeManifest, batchID } from "./manifest.mjs";
import { checkCarriers } from "./check-carriers.mjs";

const word = (n) => numberToHex(n, { size: 32 });
const publisher = numberToHex(1, { size: 20 });
const registry = numberToHex(2, { size: 20 });
const relay = word(11);
const hashes = Array.from({ length: 9 }, (_, i) => word(i));
const Manifest = {
  networkInstanceId: word(1),
  daCodecVersion: 1,
  encodedLength: 8 * 130048 + 1,
  authListCommitment: word(2),
  startHeight: 1,
  endHeight: 1,
  startExecutionTime: 1,
  endExecutionTime: 1,
  parentBlockId: word(3),
  lastBlockId: word(4),
  replayCommitment: word(5),
  blobHashesRoot: blobHashRoot(hashes),
};
const batch = { Manifest, ID: batchID(encodeManifest(Manifest)), BlobVersionedHashes: hashes };
const abi = [publishedEvent];
const carriers = [
  { groupIndex: 0, offset: 0, count: 6, txHash: word(10), blockNumber: 9, local: true },
  { groupIndex: 1, offset: 6, count: 3, txHash: relay, blockNumber: 9, local: false },
];
const report = { batchID: batch.ID, state: "included", offset: 0, count: 9, covered: 9, carriers };
const el = {
  getBlock: () => ({ hash: word(9), transactions: carriers.map((c) => c.txHash) }),
  getTransaction({ hash }) {
    const { offset, count, local } = carriers.find((c) => c.txHash === hash);
    return {
      hash,
      type: "eip4844",
      transactionIndex: carriers.findIndex((c) => c.txHash === hash),
      blockNumber: 9n,
      blockHash: word(9),
      from: local ? publisher : registry,
      blobVersionedHashes: batch.BlobVersionedHashes.slice(offset, offset + count),
    };
  },
  getTransactionReceipt({ hash }) {
    const transactionIndex = carriers.findIndex((c) => c.txHash === hash);
    const { groupIndex } = carriers[transactionIndex];
    return {
      transactionIndex,
      transactionHash: hash,
      status: "success",
      blockNumber: 9n,
      blockHash: word(9),
      logs: [
        {
          address: registry,
          transactionHash: hash,
          transactionIndex,
          blockNumber: 9n,
          blockHash: word(9),
          logIndex: transactionIndex,
          topics: encodeEventTopics({ abi, eventName: "DAPublished", args: [batch.ID] }),
          data: word(groupIndex),
        },
      ],
    };
  },
};

test("check peer and local carriers against canonical events and the complete ordered Blob slice", async () => {
  await checkCarriers(el, registry, publisher, batch, report, relay);
  const part = structuredClone(report);
  part.groupIndex = 1;
  part.offset = 6;
  part.count = part.covered = 3;
  part.carriers = [carriers[1]];
  await checkCarriers(el, registry, publisher, batch, part, relay, 1);
  await assert.rejects(
    checkCarriers(el, registry, publisher, batch, { ...part, count: 2, covered: 2 }, relay, 1),
  );
  const wrong = {
    ...el,
    getTransaction(request) {
      const tx = el.getTransaction(request);
      tx.blobVersionedHashes[2] = word(5);
      return tx;
    },
  };
  await assert.rejects(checkCarriers(wrong, registry, publisher, batch, part, relay, 1));
  await assert.rejects(checkCarriers(el, registry, publisher, batch, report, word(99)));
  const orphan = { ...el, getBlock: () => ({ ...el.getBlock(), hash: word(8) }) };
  await assert.rejects(checkCarriers(orphan, registry, publisher, batch, report, relay));
});

for (const [field, value] of Object.entries({
  offset: 1,
  count: 2,
  txHash: relay,
  blockNumber: 10,
  groupIndex: 1,
  local: false,
})) {
  test("reject incorrect carrier " + field, async () => {
    const bad = structuredClone(report);
    bad.carriers[0][field] = value;
    await assert.rejects(
      checkCarriers(el, registry, publisher, batch, bad, relay),
      assert.AssertionError,
    );
  });
}
