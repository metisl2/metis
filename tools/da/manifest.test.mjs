import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { zstdDecompressSync } from "node:zlib";
import { decodeFunctionData, encodeFunctionData } from "viem";
import { blobGroupProof } from "./blob-coverage.mjs";
import { blobCount, unpackBlob } from "./blob-packing.mjs";
import { batchID, metadataCommitment, decodeManifest, encodeManifest } from "./manifest.mjs";
import { parseProtocolJSON } from "./protocol-json.mjs";

for (const name of [
  "result-body",
  "merkle-group",
  "manifest-abi",
  "compact",
  "anchor",
  "settlement-ranges",
  "state-shards",
  "statements",
]) {
  test(`generator reproduces ${name}.json byte for byte`, () => {
    const cwd = new URL("../../spec/testvectors/", import.meta.url);
    const path = name === "result-body" ? "result-body.json" : `da/${name}.json`;
    const expected = readFileSync(new URL(path, cwd));
    const generated = execFileSync(process.execPath, [`scripts/${name}.mjs`], {
      cwd,
      maxBuffer: expected.length,
    });
    assert.deepEqual(generated, expected);
  });
}

const vectors = parseProtocolJSON(
  readFileSync(new URL("../../spec/testvectors/da/manifest-abi.json", import.meta.url), "utf8"),
);

for (const [name, archive] of [
  ["capacity", "history.tar.gz"],
  ["maximum", "maximum-recovery-history.tar.gz"],
]) {
  test(`proof inputs cover the ordered ${name} carriers`, () => {
    const root = new URL("../../spec/testvectors/", import.meta.url);
    const index = JSON.parse(readFileSync(new URL(`da/proof-inputs-${name}.json`, root)));
    assert.equal(index.Archive, archive);
    const path = fileURLToPath(new URL(`settlement-capacity/${archive}`, root));
    const file = (suffix) =>
      execFileSync("tar", ["-xOzf", path, `${name}.${suffix}`], { maxBuffer: 256 * 131072 });
    const accepted = JSON.parse(file("accepted.json"));
    assert.equal(index.AcceptedPublicValues, accepted.publicValues);
    assert.deepEqual(
      index.Batches.map((b) => b.ID),
      accepted.batches,
    );
    assert.deepEqual(
      index.Children.map((c) => c.Kind),
      [...accepted.batches.flatMap(() => [4, 5, 3]), 6],
    );
    const inputs = JSON.parse(file("inputs.json"));
    const openings = JSON.parse(readFileSync(new URL("da/published-openings.json", root)));
    assert.equal(inputs.PublishedOpenings.length, index.Batches.length);
    const blobs = file("blobs");
    let pos = 0;
    for (const [indexInRange, batch] of index.Batches.entries()) {
      const prepared = inputs.Prepared[indexInRange];
      assert.equal(prepared.ID, batch.ID);
      const opening = inputs.PublishedOpenings[indexInRange];
      assert.deepEqual(opening, openings[prepared.Parent.ConsensusRoot]);
      let published = opening.ParentPublishedAnchorRoot;
      const m = decodeManifest(batch.Manifest);
      assert.equal(batchID(batch.Manifest), batch.ID);
      assert.equal(batch.L, Number(m.encodedLength));
      assert.equal(batch.FirstBlob, pos);
      const count = blobCount(m.encodedLength);
      assert.equal(BigInt(batch.Mask), (1n << BigInt(count)) - 1n);
      const stream = Buffer.concat(
        Array.from({ length: count }, (_, i) => {
          const start = (pos + i) * 131072;
          return unpackBlob(
            blobs.subarray(start, start + 131072),
            Math.min(130048, batch.L - i * 130048),
          );
        }),
      );
      pos += count;
      const end = 4 + stream.readUInt32LE();
      const overhead = 4 + stream.length - end;
      let q = overhead;
      let r = overhead;
      let step = 0;
      for (let offset = 4; offset < end;) {
        const codec = stream.readUInt16LE(offset);
        const n = stream.readUInt32LE(offset + 2);
        const plain = Number(stream.readBigUInt64LE(offset + 6));
        const length = Number(stream.readBigUInt64LE(offset + 14));
        offset += 22;
        const frame = stream.subarray(offset, offset + length);
        offset += length;
        assert.ok(offset <= end && (codec === 0 || codec === 1));
        const body = codec === 0 ? frame : zstdDecompressSync(frame, { maxOutputLength: 16 << 20 });
        assert.equal(body.length, plain);
        q += body.length;
        let cursor = 0;
        let previous = 0;
        for (let i = 0; i < n; i++) {
          const length = body.readUInt32LE(cursor);
          cursor += 4;
          // First-parent fields and the execution root precede ValidatorKeyID and two times.
          const offset = cursor + 1 + (i === 0 ? 152 : 0) + (previous <= 1 ? 32 : 0) + 32 + 16;
          assert.ok(offset + 32 <= cursor + length);
          const plan = "0x" + body.toString("hex", offset, offset + 32);
          const anchorBytes = plan === published ? 0 : 252;
          previous = body[cursor] & 3;
          if (previous === 1) published = plan;
          cursor += length + anchorBytes;
          r += 4 + batch.Steps[step++].SSZBytes + anchorBytes;
        }
        assert.equal(cursor, body.length);
      }
      assert.deepEqual([q, r, step], [batch.Q, batch.R, batch.Steps.length]);
    }
    assert.equal(blobs.length, pos * 131072);
  });
}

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

test("Full and compact calls match independent selectors and group proofs", () => {
  const { abi } = JSON.parse(
    readFileSync(
      new URL("../../contracts/out/L1Settlement.sol/L1Settlement.json", import.meta.url),
    ),
  );
  const { hashes } = JSON.parse(
    readFileSync(new URL("../../spec/testvectors/da/merkle-group.json", import.meta.url)),
  );
  assert.deepEqual(
    vectors.publications.map(({ total, groupIndex }) => [total, groupIndex]),
    [
      [1, 0],
      [14, 2],
      [193, 0],
      [256, 42],
    ],
  );
  for (const item of vectors.publications) {
    const { total, groupIndex, full, compact } = item;
    const proof = blobGroupProof(hashes.slice(0, total), groupIndex);
    assert.equal((full.length - 2) / 2, 356 + 32 * proof.length);
    assert.equal((compact.length - 2) / 2, 132 + 32 * proof.length);
    assert.equal(batchID(item.abi), item.batchID);
    const span = (BigInt(total) << 32n) | BigInt(groupIndex);
    assert.equal(span, BigInt(item.totalAndGroupIndex));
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
    assert.equal(decoded.args[1], groupIndex);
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

import { checkedEvent } from "./publication-events.mjs";
import { packedManifest } from "./manifest.mjs";
import { toHex } from "viem";

test("registration is a static tuple and publication is exactly one word", () => {
  const address = toHex(1, { size: 20 });
  const reg = "0x38730cf6c4e8602cd3f6b76b5f4264af8471233dc5fe864821bc615b962d72d8";
  const pub = "0x44c207bde63c45d62caa42243d893ad84f973408cf3ebad54bca32556f184cda";
  for (const { batchID: id, total, abi, groupIndex: g } of vectors.publications) {
    const log = { address, topics: [reg, id], data: abi };
    const check = (entry) => checkedEvent(entry, address, id, "BatchRegistered");
    assert.deepEqual(check(log).manifest, packedManifest(decodeManifest(abi)));
    for (const bad of vectors.malformed) assert.throws(() => check({ ...log, data: bad.abi }));
    assert.throws(() => check({ ...log, topics: [pub, id] }));
    const oldReg = "0xfd1c057f9153ed68fab30ea866c76b2fe3cbb3530a232982f8de0410a9c5f845";
    const oldPub = "0x903aabc8d743e961babce11cc62a667d04baa0c6b443455b53efa09b88a70227";
    for (const topics of [[oldReg, id], [reg], [reg, id, id], [reg, reg]])
      assert.throws(() => check({ ...log, topics }));
    assert.throws(() =>
      check({
        ...log,
        data: toHex(32, { size: 32 }) + toHex(256, { size: 32 }).slice(2) + abi.slice(2),
      }),
    );
    const word = toHex(g, { size: 32 });
    const event = { address, topics: [pub, id], data: word };
    const decode = (e) => checkedEvent(e, address, id, "DAPublished", total);
    assert.equal(decode(event).groupIndex, g);
    assert.throws(() => decode({ ...event, address: toHex(2, { size: 20 }) }));
    for (const topics of [[oldPub, id], [pub], [pub, reg]])
      assert.throws(() => decode({ ...event, topics }));
    for (const data of [
      "0x",
      toHex(g, { size: 4 }),
      word.slice(0, -2),
      word + "00",
      word + word.slice(2),
      "0x01" + word.slice(4),
      toHex(43, { size: 32 }),
    ])
      assert.throws(() => decode({ ...event, data }));
    assert.throws(() => decode({ ...event, topics: [pub, id, word] }));
  }
});
