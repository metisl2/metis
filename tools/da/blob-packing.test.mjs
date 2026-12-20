import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { blobCount, unpackBlob } from "./blob-packing.mjs";

const vector = JSON.parse(
  readFileSync(new URL("../../spec/testvectors/da/blob-packing.json", import.meta.url), "utf8"),
);

test("the Manifest length determines the complete set of Blob positions", () => {
  for (const n of vector.lengths) assert.equal(blobCount(BigInt(n)), Math.ceil(n / 130048));
  assert.equal(blobCount(33162240n), 255);
  assert.equal(blobCount(33162241n), 256);
  assert.equal(blobCount(33292288n), 256);
  assert.throws(() => blobCount(0n));
  assert.throws(() => blobCount(33292289n));
});

test("Metis uses the OP group layout from the first byte through the last group", () => {
  const group = Buffer.from(vector.packed.slice(2), "hex");
  const input = Buffer.from(vector.input.slice(2), "hex");
  const blob = Buffer.alloc(131072, group);
  assert.deepEqual(unpackBlob(blob, 130048), Buffer.alloc(130048, input));
  assert.throws(() => unpackBlob(blob, 130049));
  assert.throws(() => unpackBlob(blob, 0));
});

test("prefix data is subject to the Manifest length even in the first group", () => {
  for (const { length, offset, value, error } of vector.invalid) {
    const blob = Buffer.alloc(131072);
    blob[offset] = value;
    assert.throws(() => unpackBlob(blob, length), { message: error });
  }
  const blob = Buffer.alloc(131072);
  blob[0] = 1;
  assert.equal(unpackBlob(blob, 32)[31], 1);
});
