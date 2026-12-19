// Independent ordered-list and ABI-array examples. Vary the cardinality,
// extent and bitmap widths, including the largest legal 256-Blob batch.
import { emit, keccak, uintLE } from "./reference.mjs";

const hash = (...parts) => Buffer.from(keccak(Buffer.concat(parts)), "hex");
const domain = (s) => hash(Buffer.from(s));
const word = (n) => Buffer.from(BigInt(n).toString(16).padStart(64, "0"), "hex");
const hex = (b) => "0x" + b.toString("hex");
function vector(n) {
  const batches = Array.from({ length: n }, (_, i) => domain("batch " + i));
  const replays = Array.from({ length: n }, (_, i) => domain("replay " + i));
  const bitmaps = Array.from({ length: n }, (_, i) =>
    word((1n << BigInt(i === n - 1 ? 256 : i + 1)) - 1n),
  );
  const range = Buffer.concat([1, n, 1000, 1000 + n - 1].map((v) => uintLE(v, 8).reverse()));
  return {
    batches: batches.map(hex),
    replays: replays.map(hex),
    bitmaps: bitmaps.map(hex),
    range: hex(range),
    batchCommitment: hex(hash(domain("METIS_BATCHES_V2"), word(n), ...batches)),
    replayCommitment: hex(
      replays.reduce((prev, next) => hash(domain("METIS_REPLAYS_V1"), prev, next)),
    ),
    rangePublicationCommitment: hex(
      hash(domain("METIS_RANGE_PUBLICATION_V1"), range, word(96), word(n), ...bitmaps),
    ),
  };
}
emit({ vectors: [1, 2, 64].map(vector) });
