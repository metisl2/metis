import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { batchID, decodeManifest, encodeManifest } from "./manifest.mjs";
import { parseProtocolJSON } from "./protocol-json.mjs";

const vectors = parseProtocolJSON(
  readFileSync(new URL("../../spec/testvectors/da/manifest-abi.json", import.meta.url), "utf8"),
);

test("Manifest matches independent ABI, semantic fields and BatchID at full width", () => {
  for (const { name, manifest, abi, batchID: id } of vectors.cases) {
    assert.equal(encodeManifest(manifest), abi, name);
    assert.equal(batchID(abi), id, name);
    const decoded = decodeManifest(abi);
    for (const [key, value] of Object.entries(manifest)) {
      assert.equal(decoded[key], typeof decoded[key] === "bigint" ? BigInt(value) : value, key);
    }
  }
});

test("Manifest rejects noncanonical bytes and binds field order", () => {
  for (const { reason, abi } of vectors.malformed) {
    assert.throws(() => decodeManifest(abi), reason);
  }
  const pattern = vectors.cases.find((c) => c.name === "pattern");
  for (const { reason, abi } of vectors.reordered) {
    assert.notEqual(batchID(abi), pattern.batchID, reason);
  }
});
