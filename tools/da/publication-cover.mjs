import { encodeAbiParameters, keccak256, parseAbiParameters, stringToHex } from "viem";

export const blobHashCommitment = (hashes) =>
  keccak256(encodeAbiParameters(parseAbiParameters("bytes32[]"), [hashes]));

export const publicationID = (instance, batch, offset, hashes) =>
  keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,bytes32,bytes32,uint32,bytes32[]"), [
      keccak256(stringToHex("METIS_PUBLICATION_V1")),
      instance,
      batch,
      offset,
      hashes,
    ]),
  );

export function publicationCarrier(instance, log, transaction) {
  const { batchID, publicationID: id, blobOffset } = log.args;
  const hashes = transaction.blobVersionedHashes ?? [];
  if (
    transaction.type !== "eip4844" ||
    !hashes.length ||
    transaction.hash !== log.transactionHash ||
    transaction.blockHash !== log.blockHash ||
    publicationID(instance, batchID, blobOffset, hashes) !== id
  )
    throw Error("publication does not match its Blob transaction");
  return { ...log, args: { ...log.args, versionedHashes: hashes } };
}

// Find a complete partition of the ordered manifest using actual publication events.
export function publicationCover(hashes, publications) {
  const starts = new Map();
  for (const event of publications) {
    const { blobOffset, versionedHashes } = event.args;
    if (
      !versionedHashes.length ||
      !versionedHashes.every((hash, i) => hash === hashes[blobOffset + i])
    )
      continue;
    const ranges = starts.get(blobOffset) ?? [];
    ranges.push(event);
    starts.set(blobOffset, ranges);
  }
  const previous = new Map([[0, null]]);
  for (let i = 0; i < hashes.length; i++) {
    if (!previous.has(i)) continue;
    for (const event of starts.get(i) ?? []) {
      const end = i + event.args.versionedHashes.length;
      if (!previous.has(end)) previous.set(end, event);
    }
  }
  if (!previous.has(hashes.length)) return;
  const path = [];
  for (let end = hashes.length; end > 0;) {
    const event = previous.get(end);
    path.push(event);
    end = event.args.blobOffset;
  }
  return path.reverse();
}
