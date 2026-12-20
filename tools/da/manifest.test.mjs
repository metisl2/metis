import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { decodeFunctionData, encodeFunctionData } from "viem";
import { blobRangeProof } from "./blob-coverage.mjs";
import { batchID, metadataCommitment, decodeManifest, encodeManifest } from "./manifest.mjs";
import { parseProtocolJSON } from "./protocol-json.mjs";

for (const name of ["merkle-range", "manifest-abi"]) {
  test(`generator reproduces ${name}.json byte for byte`, () => {
    const cwd = new URL("../../spec/testvectors/", import.meta.url);
    const generated = execFileSync(process.execPath, [`scripts/${name}.mjs`], { cwd });
    assert.deepEqual(generated, readFileSync(new URL(`da/${name}.json`, cwd)));
  });
}

const vectors = parseProtocolJSON(
  readFileSync(new URL("../../spec/testvectors/da/manifest-abi.json", import.meta.url), "utf8"),
);

test("Manifest matches independent ABI, semantic fields and BatchID at full width", () => {
  for (const { name, manifest, abi, metadataCommitment: metadata, batchID: id } of vectors.cases) {
    assert.equal(encodeManifest(manifest), abi, name);
    assert.equal(metadataCommitment(abi), metadata, name);
    assert.equal(batchID(abi), id, name);
    const decoded = decodeManifest(abi);
    for (const [key, value] of Object.entries(manifest)) {
      assert.equal(decoded[key], typeof decoded[key] === "bigint" ? BigInt(value) : value, key);
    }
  }
});

test("Every metadata field binds the ID independently of the Blob root", () => {
  const pattern = vectors.cases.find((c) => c.name === "pattern");
  const manifest = decodeManifest(pattern.abi);
  for (const [name, value] of Object.entries(manifest)) {
    let changed;
    if (typeof value === "string") {
      changed = "0x" + (BigInt(value) ^ 1n).toString(16).padStart(64, "0");
    } else {
      changed = typeof value === "number" ? value ^ 1 : value ^ 1n;
    }
    const raw = encodeManifest({ ...manifest, [name]: changed });
    assert.notEqual(batchID(raw), pattern.batchID, name);
    if (name === "blobHashesRoot") {
      assert.equal(metadataCommitment(raw), pattern.metadataCommitment);
    } else {
      assert.notEqual(metadataCommitment(raw), pattern.metadataCommitment, name);
      assert.equal(decodeManifest(raw).blobHashesRoot, manifest.blobHashesRoot);
    }
  }
});

test("Full and compact calls match independent selectors and range proofs", () => {
  const { abi } = JSON.parse(
    readFileSync(
      new URL("../../contracts/out/L1Settlement.sol/L1Settlement.json", import.meta.url),
    ),
  );
  const { hashes } = JSON.parse(
    readFileSync(new URL("../../spec/testvectors/da/merkle-range.json", import.meta.url)),
  );
  for (const item of vectors.publications) {
    const { total, offset, count, full, compact } = item;
    const proof = blobRangeProof(
      Array.from({ length: total }, (_, i) => hashes[i % 63]),
      offset,
      count,
    );
    assert.equal((full.length - 2) / 2, 356 + 32 * proof.length);
    assert.equal((compact.length - 2) / 2, 132 + 32 * proof.length);
    assert.equal(batchID(item.abi), item.batchID);
    const span = (BigInt(total) << 32n) | BigInt(offset);
    assert.equal(span, BigInt(item.blobRange));
    assert.equal(
      encodeFunctionData({
        abi,
        functionName: "publishDACompact",
        args: [metadataCommitment(item.abi), span, proof],
      }),
      compact,
    );
    const decoded = decodeFunctionData({ abi, data: full });
    assert.equal(decoded.functionName, "publishDA");
    assert.equal(decoded.args[1], offset);
    assert.deepEqual(decoded.args[2], proof);
    assert.equal(full.slice(10, 522), item.abi.slice(2));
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
