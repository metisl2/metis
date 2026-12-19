import {
  encodeAbiParameters,
  encodePacked,
  isHash,
  keccak256,
  parseAbiParameters,
  stringToHex,
  zeroHash,
  type Hash,
} from "viem";

export const maxSettledBatches = 64;
const domain = (name: string) => keccak256(stringToHex(name));
const batchesDomain = domain("METIS_BATCHES_V2");
const replaysDomain = domain("METIS_REPLAYS_V1");
const publicationDomain = domain("METIS_RANGE_PUBLICATION_V1");

// The ordered list has no ABI offset. Its count is a full big-endian word.
// A singleton commitment is distinct from the ID used for DA publication.
export function batchCommitment(batches: readonly Hash[]): Hash {
  if (
    !batches.length ||
    batches.length > maxSettledBatches ||
    new Set(batches.map((id) => id.toLowerCase())).size !== batches.length ||
    batches.some((id) => !isHash(id) || id === zeroHash)
  )
    throw Error("invalid settlement batch list");
  return keccak256(
    encodePacked(
      ["bytes32", "uint256", "bytes32[]"],
      [batchesDomain, BigInt(batches.length), batches],
    ),
  );
}

export function replayCommitment(replays: readonly Hash[]): Hash {
  if (
    !replays.length ||
    replays.length > maxSettledBatches ||
    replays.some((id) => !isHash(id) || id === zeroHash)
  )
    throw Error("invalid replay list");
  return replays.reduce((prior, next) =>
    keccak256(
      encodeAbiParameters(parseAbiParameters("bytes32,bytes32,bytes32"), [
        replaysDomain,
        prior,
        next,
      ]),
    ),
  );
}

// Standard ABI. Word 2 is offset 96, then count and ordered bitmap words.
// Use the actual L1 words to reconstruct a claim and independent full masks
// from the authenticated Blob counts to check availability.
export function rangePublicationCommitment(range: Hash, bitmaps: readonly bigint[]): Hash {
  if (
    !isHash(range) ||
    !bitmaps.length ||
    bitmaps.length > maxSettledBatches ||
    bitmaps.some((mask) => mask <= 0n || mask >= 1n << 256n)
  )
    throw Error("invalid range publication");
  return keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,bytes32,uint256[]"), [
      publicationDomain,
      range,
      bitmaps,
    ]),
  );
}
