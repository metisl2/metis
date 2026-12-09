import { encodeAbiParameters, keccak256, parseAbiParameters, stringToHex } from "viem";

const domain = (label) => keccak256(stringToHex(label));
const leaf = domain("METIS_BLOB_LEAF_V1");
const pad = domain("METIS_BLOB_PAD_V1");
const node = domain("METIS_BLOB_NODE_V1");
export const blobRootDomain = domain("METIS_BLOB_ROOT_V1");
const index = parseAbiParameters("bytes32,uint32");
const leafABI = parseAbiParameters("bytes32,uint32,bytes32");
const nodeABI = parseAbiParameters("bytes32,bytes32,bytes32");
const hash = (types, values) => keccak256(encodeAbiParameters(types, values));

function blobTree(hashes) {
  let width = 1;
  while (width < hashes.length) width *= 2;
  const tree = Array.from({ length: width * 2 });
  for (let i = 0; i < width; i++) {
    tree[width + i] =
      i < hashes.length ? hash(leafABI, [leaf, i, hashes[i]]) : hash(index, [pad, i]);
  }
  for (let i = width - 1; i > 0; i--) tree[i] = hash(nodeABI, [node, tree[i * 2], tree[i * 2 + 1]]);
  return tree;
}

export const blobHashRoot = (hashes) =>
  hash(leafABI, [blobRootDomain, hashes.length, blobTree(hashes)[1]]);

export function blobRangeProof(hashes, offset, count) {
  if (
    !Number.isInteger(offset) ||
    !Number.isInteger(count) ||
    offset < 0 ||
    count < 1 ||
    offset + count > hashes.length
  )
    throw Error("invalid Blob proof range");
  const tree = blobTree(hashes);
  const end = offset + count;
  const proof = [];
  function walk(i, left, right) {
    if (left >= hashes.length || (offset <= left && right <= end)) return;
    if (right <= hashes.length && (right <= offset || left >= end)) {
      proof.push(tree[i]);
      return;
    }
    const mid = (left + right) / 2;
    walk(i * 2, left, mid);
    walk(i * 2 + 1, mid, right);
  }
  walk(1, 0, tree.length / 2);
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
