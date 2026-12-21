import {
  concatHex,
  toHex,
  encodeAbiParameters,
  keccak256,
  parseAbiParameters,
  stringToHex,
} from "viem";

const domain = (label) => keccak256(stringToHex(label));
const leaf = domain("METIS_BLOB_GROUP_V1");
const node = domain("METIS_BLOB_NODE_V1");
export const blobRootDomain = domain("METIS_BLOB_ROOT_V1");
const leafABI = parseAbiParameters("bytes32,uint32,bytes32");
const nodeABI = parseAbiParameters("bytes32,bytes32,bytes32");
const hash = (types, values) => keccak256(encodeAbiParameters(types, values));

export const blobsPerGroup = 6;
export function groupCount(total) {
  if (!Number.isInteger(total) || total < 1 || total > 256) throw Error("invalid Blob count");
  return Math.ceil(total / blobsPerGroup);
}

export function groupBounds(total, groupIndex) {
  const groups = groupCount(total);
  if (!Number.isInteger(groupIndex) || groupIndex < 0 || groupIndex >= groups)
    throw Error("invalid Blob group");
  const offset = groupIndex * blobsPerGroup;
  return { offset, count: Math.min(blobsPerGroup, total - offset) };
}

export function groupLeaf(hashes, g) {
  const { offset, count } = groupBounds(hashes.length, g);
  return keccak256(
    concatHex([leaf, toHex(g, { size: 32 }), ...hashes.slice(offset, offset + count)]),
  );
}

const split = (n) => 1 << (31 - Math.clz32(n - 1));

function subtree(hashes, left, right) {
  if (right - left === 1) return groupLeaf(hashes, left);
  const mid = left + split(right - left);
  return hash(nodeABI, [node, subtree(hashes, left, mid), subtree(hashes, mid, right)]);
}

export function blobHashRoot(hashes) {
  const groups = groupCount(hashes.length);
  return hash(leafABI, [blobRootDomain, hashes.length, subtree(hashes, 0, groups)]);
}

export function blobGroupProof(hashes, g) {
  groupBounds(hashes.length, g);
  const proof = [];
  function walk(left, right) {
    if (right - left === 1) return;
    const mid = left + split(right - left);
    if (g < mid) {
      walk(left, mid);
      proof.push(subtree(hashes, mid, right));
    } else {
      walk(mid, right);
      proof.push(subtree(hashes, left, mid));
    }
  }
  walk(0, groupCount(hashes.length));
  return proof;
}

function publicationExtent(log, total) {
  const g = log.args.groupIndex;
  if (
    log.topics.length !== 2 ||
    log.topics[1] !== log.args.batchID ||
    log.data !== toHex(g, { size: 32 }) ||
    log.removed
  )
    throw Error("invalid publication event");
  return groupBounds(total, g);
}

export function publicationGroup(log, total) {
  publicationExtent(log, total);
  return log.args.groupIndex;
}

export function publicationCarrier(log, transaction, total) {
  const { offset, count } = publicationExtent(log, total);
  const versionedHashes = transaction.blobVersionedHashes ?? [];
  if (
    transaction.type !== "eip4844" ||
    versionedHashes.length !== count ||
    transaction.hash !== log.transactionHash ||
    transaction.blockHash !== log.blockHash ||
    transaction.transactionIndex !== log.transactionIndex ||
    transaction.blockNumber !== log.blockNumber
  )
    throw Error("publication does not match its Blob transaction");
  return { log, offset, versionedHashes };
}

export function earlierLog(a, b) {
  return (
    a.blockNumber < b.blockNumber ||
    (a.blockNumber === b.blockNumber &&
      (a.transactionIndex < b.transactionIndex ||
        (a.transactionIndex === b.transactionIndex && a.logIndex < b.logIndex)))
  );
}

// A wrapper can emit several events, all referring to this same offset.
export function beaconOffsets(transactions, count) {
  let offset = 0;
  const offsets = new Map();
  for (const tx of transactions) {
    offsets.set(tx.hash, offset);
    offset += tx.blobVersionedHashes?.length ?? 0;
  }
  if (offset !== count) throw Error("Beacon Blob count differs from execution block");
  return offsets;
}

// Preserve every matching carrier as an independent download source for its positions.
export function blobPositions(count, publications) {
  const positions = new Map();
  for (const { log, offset, versionedHashes } of publications) {
    if (offset + versionedHashes.length > count) throw Error("publication exceeds Batch extent");
    for (const [index, hash] of versionedHashes.entries()) {
      const position = offset + index;
      const refs = positions.get(position) ?? [];
      if (refs.length && refs[0].hash !== hash) throw Error("conflicting Blob position");
      if (
        !refs.some(
          (r) => r.log.blockHash === log.blockHash && r.log.transactionHash === log.transactionHash,
        )
      )
        refs.push({ log, index, hash });
      positions.set(position, refs);
    }
  }
  return positions;
}
