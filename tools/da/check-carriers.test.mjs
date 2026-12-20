import assert from "node:assert/strict";
import test from "node:test";
import {
  encodeAbiParameters,
  encodeEventTopics,
  numberToHex,
  parseAbi,
  parseAbiParameters,
} from "viem";
import { checkCarriers } from "./check-carriers.mjs";

const word = (n) => numberToHex(n, { size: 32 });
const publisher = numberToHex(1, { size: 20 });
const registry = numberToHex(2, { size: 20 });
const relay = word(11);
const batch = { ID: word(42), BlobVersionedHashes: [word(1), word(2), word(3), word(4)] };
const abi = parseAbi(["event DAPublished(bytes32 indexed batchId, uint32 offset, uint32 count)"]);
const carriers = [
  { offset: 0, count: 1, txHash: word(10), blockNumber: 9, local: true },
  { offset: 1, count: 1, txHash: relay, blockNumber: 9, local: false },
  { offset: 2, count: 2, txHash: word(12), blockNumber: 9, local: true },
].map((c) => ({ ...c, publication: { offset: c.offset, count: c.count } }));
const report = { batchID: batch.ID, state: "included", offset: 0, count: 4, covered: 4, carriers };
const el = {
  getBlock: () => ({ hash: word(9), transactions: carriers.map((c) => c.txHash) }),
  getTransaction({ hash }) {
    const { offset, count, local } = carriers.find((c) => c.txHash === hash);
    return {
      hash,
      blockHash: word(9),
      from: local ? publisher : registry,
      blobVersionedHashes: batch.BlobVersionedHashes.slice(offset, offset + count),
    };
  },
  getTransactionReceipt({ hash }) {
    const transactionIndex = carriers.findIndex((c) => c.txHash === hash);
    const { offset, count } = carriers[transactionIndex];
    return {
      transactionIndex,
      transactionHash: hash,
      status: "success",
      blockNumber: 9n,
      blockHash: word(9),
      logs: [
        {
          address: registry,
          topics: encodeEventTopics({ abi, eventName: "DAPublished", args: [batch.ID] }),
          data: encodeAbiParameters(parseAbiParameters("uint32,uint32"), [offset, count]),
        },
      ],
    };
  },
};

test("check peer and local carriers against canonical events and the complete ordered Blob slice", async () => {
  await checkCarriers(el, registry, publisher, batch, report, relay);
  const part = structuredClone(report);
  part.offset = 3;
  part.count = part.covered = 1;
  part.carriers = [{ ...carriers[2], offset: 3, count: 1 }];
  await checkCarriers(el, registry, publisher, batch, part, undefined, 3, 1);
  const wrong = structuredClone(batch);
  wrong.BlobVersionedHashes[2] = word(5);
  await assert.rejects(checkCarriers(el, registry, publisher, wrong, part, undefined, 3, 1));
  await assert.rejects(checkCarriers(el, registry, publisher, batch, report, word(99)));
  const orphan = { ...el, getBlock: () => ({ ...el.getBlock(), hash: word(8) }) };
  await assert.rejects(checkCarriers(orphan, registry, publisher, batch, report, relay));
});

for (const [field, value] of Object.entries({
  offset: 1,
  count: 2,
  txHash: relay,
  blockNumber: 10,
  publication: { offset: 0, count: 2 },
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
