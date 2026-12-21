import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import {
  beaconOffsets,
  blobHashRoot,
  blobPositions,
  blobGroupProof,
  groupLeaf,
  groupBounds,
  publicationCarrier,
} from "./blob-coverage.mjs";
import { toHex } from "viem";

test("Merkle groups match the shared vectors", () => {
  const v = JSON.parse(
    readFileSync(new URL("../../spec/testvectors/da/merkle-group.json", import.meta.url)),
  );
  for (const { total, groupIndex: g, offset, count, leaf, root, proof } of v.cases) {
    const hashes = v.hashes.slice(0, total);
    assert.deepEqual(groupBounds(total, g), { offset, count });
    assert.equal(groupLeaf(hashes, g), leaf);
    assert.equal(blobHashRoot(hashes), root);
    assert.deepEqual(blobGroupProof(hashes, g), proof);
  }
  for (const n of [0, 257]) {
    assert.throws(() => blobHashRoot(Array(n)), /count/);
    assert.throws(() => blobGroupProof(Array(n), 0), /count/);
  }
  for (const g of [-1, 0.5, 1, 0xffffffff])
    assert.throws(() => blobGroupProof(Array(2), g), /group/);
});

test("whole groups preserve independent sources and wrapper positions", () => {
  const carrier = (g, n, hashes, txHash = "tx") => {
    const tx = {
      hash: txHash,
      blockHash: "block",
      transactionIndex: 2,
      blockNumber: 1n,
      type: "eip4844",
      blobVersionedHashes: hashes,
    };
    const log = {
      topics: ["topic", "id"],
      args: { batchID: "id", groupIndex: g },
      data: toHex(g, { size: 32 }),
      transactionHash: txHash,
      blockHash: "block",
      transactionIndex: 2,
      blockNumber: 1n,
      logIndex: g,
    };
    return publicationCarrier(log, tx, n);
  };
  const hashes = Array(6).fill("h");
  const a = carrier(0, 12, hashes),
    b = carrier(1, 12, hashes);
  const positions = blobPositions(12, [b, a, b, carrier(1, 12, hashes, "copy")]);
  const block = [
    { hash: "before", blobVersionedHashes: ["a", "b"] },
    { hash: "tx", blobVersionedHashes: hashes },
  ];
  const offsets = beaconOffsets(block, 8);
  assert.throws(() => beaconOffsets(block, 9), /count/);
  assert.equal(blobPositions(12, [a, a]).size, 6);
  assert.equal(positions.size, 12);
  for (let i = 0; i < 6; i++) {
    assert.equal(positions.get(i)[0].index, i);
    assert.equal(positions.get(i + 6)[0].index, i);
    assert.equal(positions.get(i + 6).length, 2);
    for (const pos of [i, i + 6]) {
      const { log, index } = positions.get(pos)[0];
      assert.equal(offsets.get(log.transactionHash) + index, 2 + i);
    }
  }
  assert.throws(
    () => blobPositions(12, [b, carrier(1, 12, Array(6).fill("other"))]),
    /conflicting/,
  );
  assert.throws(() => carrier(1, 12, hashes.slice(3)), /Blob transaction/);
  assert.throws(() => carrier(1, 6, hashes), /group/);
  assert.equal(carrier(1, 9, hashes.slice(3)).offset, 6);
});
