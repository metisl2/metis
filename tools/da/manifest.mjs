import assert from "node:assert/strict";
import {
  concatHex,
  decodeAbiParameters,
  encodeAbiParameters,
  encodePacked,
  keccak256,
  parseAbiParameters,
  size,
  sliceHex,
  stringToHex,
} from "viem";

const tuple = parseAbiParameters(
  "(bytes32 networkInstanceId, uint96 codecAndLength, bytes32 authListCommitment, bytes32 range, bytes32 parentBlockId, bytes32 lastBlockId, bytes32 replayCommitment, bytes32 blobHashesRoot)",
);
const metadataDomain = keccak256(stringToHex("METIS_BATCH_METADATA_V1"));
const domain = keccak256(stringToHex("METIS_BATCH_V2"));

// Eight inline ABI words. Word 1 is uint96 with zeroes in [0,20),
// BE32(codec) in [20,24) and BE64(length) in [24,32). Word 3 is bytes32,
// four BE64 lanes in height then execution-time order, without padding.
export function packedManifest(m) {
  return {
    networkInstanceId: m.networkInstanceId,
    codecAndLength: BigInt(
      encodePacked(["uint32", "uint64"], [m.daCodecVersion, BigInt(m.encodedLength)]),
    ),
    authListCommitment: m.authListCommitment,
    range: encodePacked(
      ["uint64", "uint64", "uint64", "uint64"],
      [m.startHeight, m.endHeight, m.startExecutionTime, m.endExecutionTime].map(BigInt),
    ),
    parentBlockId: m.parentBlockId,
    lastBlockId: m.lastBlockId,
    replayCommitment: m.replayCommitment,
    blobHashesRoot: m.blobHashesRoot,
  };
}

export function encodeManifest(m) {
  return encodeAbiParameters(tuple, [packedManifest(m)]);
}

export function decodeManifest(raw) {
  assert.equal(size(raw), 256, "invalid manifest length");
  assert.equal(BigInt(sliceHex(raw, 32, 52)), 0n, "noncanonical uint96 padding");
  const [{ codecAndLength, range, ...fields }] = decodeAbiParameters(tuple, raw);
  // Read the low 64 bits and remaining 32 bits separately. Each range
  // lane starts at a byte offset within word 3, most significant byte first.
  return {
    ...fields,
    daCodecVersion: Number(codecAndLength >> 64n),
    encodedLength: codecAndLength & ((1n << 64n) - 1n),
    startHeight: BigInt(sliceHex(range, 0, 8)),
    endHeight: BigInt(sliceHex(range, 8, 16)),
    startExecutionTime: BigInt(sliceHex(range, 16, 24)),
    endExecutionTime: BigInt(sliceHex(range, 24, 32)),
  };
}

export function metadataCommitment(raw) {
  decodeManifest(raw);
  return keccak256(concatHex([metadataDomain, sliceHex(raw, 0, 224)]));
}

export function batchID(raw) {
  return keccak256(concatHex([domain, metadataCommitment(raw), sliceHex(raw, 224)]));
}
