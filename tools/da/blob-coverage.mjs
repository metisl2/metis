import { encodeAbiParameters, keccak256, parseAbiParameters, stringToHex } from "viem";

const domain = (label) => keccak256(stringToHex(label));
const leaf = domain("METIS_BLOB_LEAF_V1");
const node = domain("METIS_BLOB_NODE_V1");
export const blobRootDomain = domain("METIS_BLOB_ROOT_V1");
const leafABI = parseAbiParameters("bytes32,uint32,bytes32");
const nodeABI = parseAbiParameters("bytes32,bytes32,bytes32");
const hash = (types, values) => keccak256(encodeAbiParameters(types, values));

function checkTotal(total) {
  if (!Number.isInteger(total) || total < 1 || total > 256) throw Error("invalid Blob count");
}

const split = (n) => 1 << (31 - Math.clz32(n - 1));

function subtree(hashes, left, right) {
  if (right - left === 1) return hash(leafABI, [leaf, left, hashes[left]]);
  const mid = left + split(right - left);
  return hash(nodeABI, [node, subtree(hashes, left, mid), subtree(hashes, mid, right)]);
}

export function blobHashRoot(hashes) {
  checkTotal(hashes.length);
  return hash(leafABI, [blobRootDomain, hashes.length, subtree(hashes, 0, hashes.length)]);
}

export function blobRangeProof(hashes, offset, count) {
  checkTotal(hashes.length);
  if (
    !Number.isInteger(offset) ||
    !Number.isInteger(count) ||
    offset < 0 ||
    offset >= hashes.length ||
    count < 1 ||
    count > hashes.length - offset
  )
    throw Error("invalid Blob proof range");
  const end = offset + count;
  const proof = [];
  function walk(left, right) {
    if (offset <= left && right <= end) return;
    if (right <= offset || left >= end) {
      proof.push(subtree(hashes, left, right));
      return;
    }
    const mid = left + split(right - left);
    walk(left, mid);
    walk(mid, right);
  }
  walk(0, hashes.length);
  return proof;
}

export function publicationCarrier(log, transaction) {
  const hashes = transaction.blobVersionedHashes ?? [];
  if (
    transaction.type !== "eip4844" ||
    !hashes.length ||
    hashes.length !== log.args.count ||
    transaction.hash !== log.transactionHash ||
    transaction.blockHash !== log.blockHash
  )
    throw Error("publication does not match its Blob transaction");
  return { ...log, args: { ...log.args, versionedHashes: hashes } };
}

export function earlierLog(a, b) {
  return (
    a.blockNumber < b.blockNumber ||
    (a.blockNumber === b.blockNumber &&
      (a.transactionIndex < b.transactionIndex ||
        (a.transactionIndex === b.transactionIndex && a.logIndex < b.logIndex)))
  );
}

// Preserve every matching carrier as an independent download source for its positions.
export function blobPositions(count, publications) {
  const positions = new Map();
  for (const log of publications) {
    const { offset, versionedHashes } = log.args;
    if (offset + versionedHashes.length > count) throw Error("publication exceeds Batch extent");
    for (const [index, hash] of versionedHashes.entries()) {
      const position = offset + index;
      const refs = positions.get(position) ?? [];
      if (refs.length && refs[0].hash !== hash) throw Error("conflicting Blob position");
      refs.push({ log, index, hash });
      positions.set(position, refs);
    }
  }
  return positions;
}
