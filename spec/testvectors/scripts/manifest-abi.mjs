// Width and ordering tests for the wire codec. Admission checks on supported
// codec versions, heights and Blob resource limits run separately.
import assert from "node:assert/strict";
import { encodeAbiParameters } from "viem";
import { readVector, emit, keccak } from "./reference.mjs";

const hex = (bytes) => "0x" + bytes.toString("hex");
const hash = (bytes) => Buffer.from(keccak(bytes), "hex");
const domain = hash(Buffer.from("METIS_BATCH_V2"));
const field = (byte) => Buffer.alloc(32, byte);
const [network, auth, parent, last, replay, blobs] = [1, 2, 3, 4, 5, 6].map(field);
const maximum = (1n << 64n) - 1n;

function sample(
  name,
  daCodecVersion,
  encodedLength,
  startHeight,
  endHeight,
  startExecutionTime,
  endExecutionTime,
) {
  const manifest = {
    networkInstanceId: hex(network),
    daCodecVersion,
    authListCommitment: hex(auth),
    startHeight,
    endHeight,
    startExecutionTime,
    endExecutionTime,
    parentBlockId: hex(parent),
    lastBlockId: hex(last),
    replayCommitment: hex(replay),
    encodedLength,
    blobHashesRoot: hex(blobs),
  };
  const codec = Buffer.alloc(32);
  codec.writeUInt32BE(daCodecVersion, 20);
  codec.writeBigUInt64BE(encodedLength, 24);
  const range = Buffer.alloc(32);
  range.writeBigUInt64BE(startHeight, 0);
  range.writeBigUInt64BE(endHeight, 8);
  range.writeBigUInt64BE(startExecutionTime, 16);
  range.writeBigUInt64BE(endExecutionTime, 24);
  const words = [network, codec, auth, range, parent, last, replay, blobs];
  const bytes = Buffer.concat(words);
  const abi = encodeAbiParameters(
    words.map((_, i) => ({ type: i === 1 ? "uint96" : "bytes32" })),
    words.map((word, i) => (i === 1 ? (BigInt(daCodecVersion) << 64n) | encodedLength : hex(word))),
  );
  assert.equal(bytes.length, 256);
  assert.equal(abi, hex(bytes));
  const metadata = hash(
    Buffer.concat([hash(Buffer.from("METIS_BATCH_METADATA_V1")), ...words.slice(0, 7)]),
  );
  return {
    name,
    manifest,
    abi,
    metadataCommitment: hex(metadata),
    batchID: hex(hash(Buffer.concat([domain, metadata, blobs]))),
  };
}

const cases = [
  sample(
    "pattern",
    0x11223344,
    0x5566778899aabbccn,
    0x0102030405060708n,
    0x1112131415161718n,
    0x8182838485868788n,
    0xf1f2f3f4f5f6f7f8n,
  ),
  sample("maximum", 0xffffffff, maximum, maximum, maximum, maximum, maximum),
  sample("minimum", 1, 1n, 1n, 1n, 1n, 1n),
];
const original = Buffer.from(cases[0].abi.slice(2), "hex");
const malformed = [];
for (const offset of [32, 51]) {
  const changed = Buffer.from(original);
  changed[offset] = 1;
  malformed.push({ reason: "padding" + offset, abi: hex(changed) });
}
malformed.push({ reason: "truncated", abi: hex(original.subarray(0, 255)) });
for (const length of [257, 320, 384]) {
  malformed.push({ reason: "length" + length, abi: hex(Buffer.concat([original], length)) });
}

// These encodings are structurally valid. A verifier binds them to their
// own BatchID and cannot substitute them for the pattern above.
const reordered = [];
for (const [reason, offset, first, second] of [
  ["lengthBeforeCodec", 52, 4, 8],
  ["reverseHeights", 96, 8, 8],
  ["reverseTimes", 112, 8, 8],
  ["timesBeforeHeights", 96, 16, 16],
  ["rangeBeforeAuth", 64, 32, 32],
  ["reverseBlockIDs", 128, 32, 32],
  ["reverseRoots", 192, 32, 32],
]) {
  const changed = Buffer.from(original);
  original.subarray(offset, offset + first).copy(changed, offset + second);
  original.subarray(offset + first, offset + first + second).copy(changed, offset);
  reordered.push({ reason, abi: hex(changed) });
}
// Build the two calls directly from words, independently of the contract ABI.
const be = (n) => BigInt(n).toString(16).padStart(64, "0");
const selector = (signature) => "0x" + keccak(Buffer.from(signature)).slice(0, 8);
const publications = readVector("da/merkle-group.json")
  .cases.filter(({ total, groupIndex }) => ({ 1: 0, 14: 2, 193: 0, 256: 42 })[total] === groupIndex)
  .map(({ total, groupIndex, offset, count, proof, root }) => {
    const data = sample("publication", 1, BigInt(total * 130048), 1n, 1n, 1n, 1n);
    const totalAndGroupIndex = (BigInt(total) << 32n) | BigInt(groupIndex);
    const tail = be(proof.length) + proof.map((h) => h.slice(2)).join("");
    const abi = data.abi.slice(0, -64) + root.slice(2);
    const m = data.metadataCommitment;
    const batchID = hex(
      hash(Buffer.concat([domain, Buffer.from(m.slice(2) + root.slice(2), "hex")])),
    );
    const full =
      selector(
        "publishDA((bytes32,uint96,bytes32,bytes32,bytes32,bytes32,bytes32,bytes32),uint32,bytes32[])",
      ) +
      abi.slice(2) +
      be(groupIndex) +
      be(320) +
      tail;
    const compact =
      selector("publishDACompact(bytes32,uint64,bytes32[])") +
      m.slice(2) +
      be(totalAndGroupIndex) +
      be(96) +
      tail;
    return { total, groupIndex, offset, count, abi, batchID, totalAndGroupIndex, full, compact };
  });
emit({ cases, malformed, reordered, publications });
