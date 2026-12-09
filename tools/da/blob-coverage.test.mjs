import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { blobHashRoot, blobPositions, blobRangeProof } from "./blob-coverage.mjs";

test("Merkle range matches the shared vector", () => {
  const v = JSON.parse(
    readFileSync(new URL("../../spec/testvectors/da/merkle-range.json", import.meta.url)),
  );
  assert.equal(blobHashRoot(v.hashes), v.root);
  assert.deepEqual(blobRangeProof(v.hashes, v.offset, v.count), v.proof);
  for (const { total, offset, count, root, proof } of v.boundaries) {
    const hashes = Array.from({ length: total }, (_, i) => v.hashes[i % 63]);
    assert.equal(blobHashRoot(hashes), root);
    assert.deepEqual(blobRangeProof(hashes, offset, count), proof);
  }
});

test("overlapping publishers provide independent downloads by position", () => {
  const first = { args: { offset: 1, versionedHashes: ["a", "b"] } };
  const second = { args: { offset: 0, versionedHashes: ["a", "a"] } };
  const positions = blobPositions(3, [first, second]);
  assert.deepEqual(
    Array.from({ length: 3 }, (_, i) => positions.get(i).map((ref) => ref.hash)),
    [["a"], ["a", "a"], ["b"]],
  );
  assert.throws(
    () => blobPositions(3, [first, { args: { offset: 1, versionedHashes: ["b"] } }]),
    /conflicting/,
  );
});
