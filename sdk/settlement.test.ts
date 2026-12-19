import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { zeroHash, type Hash } from "viem";
import { batchCommitment, replayCommitment, rangePublicationCommitment } from "./settlement.ts";

interface Vector {
  batches: Hash[];
  replays: Hash[];
  bitmaps: Hash[];
  range: Hash;
  batchCommitment: Hash;
  replayCommitment: Hash;
  rangePublicationCommitment: Hash;
}
const { vectors }: { vectors: Vector[] } = JSON.parse(
  readFileSync(new URL("../spec/testvectors/da/settlement-ranges.json", import.meta.url), "utf8"),
);
test("ordered settlement commitments match explicit 1, 2 and 64 batch encodings", () => {
  assert.deepEqual(
    vectors.map((v) => v.batches.length),
    [1, 2, 64],
  );
  for (const v of vectors) {
    assert.equal(batchCommitment(v.batches), v.batchCommitment);
    assert.notEqual(v.batchCommitment, v.batches[0]);
    assert.equal(replayCommitment(v.replays), v.replayCommitment);
    assert.equal(
      rangePublicationCommitment(v.range, v.bitmaps.map(BigInt)),
      v.rangePublicationCommitment,
    );
  }
});
test("batch order, count, extent and partial coverage change the public inputs", () => {
  const [one, two, max] = vectors;
  assert.equal(replayCommitment(one.replays), one.replays[0]);
  assert.notEqual(batchCommitment(two.batches.toReversed()), two.batchCommitment);
  assert.notEqual(batchCommitment(two.batches.slice(0, 1)), two.batchCommitment);
  assert.notEqual(replayCommitment(two.replays.toReversed()), two.replayCommitment);
  const masks = two.bitmaps.map(BigInt);
  for (const bad of [masks.toReversed(), [masks[0], masks[1] - 1n]]) {
    assert.notEqual(rangePublicationCommitment(two.range, bad), two.rangePublicationCommitment);
  }
  assert.notEqual(rangePublicationCommitment(one.range, masks), two.rangePublicationCommitment);
  for (const bad of [[], [zeroHash], [...one.batches, ...one.batches], [...max.batches, two.range]])
    assert.throws(() => batchCommitment(bad));
  assert.throws(() => rangePublicationCommitment(two.range, [0n, 1n]));
});
