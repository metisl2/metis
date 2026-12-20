import { emit, keccak } from "./reference.mjs";

const digest = (...words) => Buffer.from(keccak(Buffer.concat(words)), "hex");
const domain = (name) => digest(Buffer.from("METIS_BLOB_" + name + "_V1"));
const hex = (bytes) => "0x" + bytes.toString("hex");
function word(i) {
  const bytes = Buffer.alloc(32);
  bytes.writeUInt32BE(i, 28);
  return bytes;
}
const hashes = Array.from({ length: 256 }, (_, i) => {
  const bytes = word(i % 63);
  bytes[0] = 1;
  return bytes;
});

// Pair adjacent nodes bottom-up. Siblings emerge in level order, so sort
// their global positions before emitting the left-to-right wire proof.
function vector(total, offset, count) {
  let level = hashes.slice(0, total).map((value, i) => ({
    i,
    value: digest(domain("LEAF"), word(i), value),
    hit: offset <= i && i < offset + count,
  }));
  const siblings = [];
  while (level.length > 1) {
    const next = [];
    for (let i = 0; i < level.length; i += 2) {
      const a = level[i];
      const b = level[i + 1];
      if (!b) {
        next.push(a);
        break;
      }
      if (a.hit !== b.hit) siblings.push(a.hit ? b : a);
      next.push({ i: a.i, value: digest(domain("NODE"), a.value, b.value), hit: a.hit || b.hit });
    }
    level = next;
  }
  return {
    root: hex(digest(domain("ROOT"), word(total), level[0].value)),
    proof: siblings.sort((a, b) => a.i - b.i).map(({ value }) => hex(value)),
  };
}

const boundaries = [
  [1, 0, 1],
  [2, 1, 1],
  [3, 0, 2],
  [128, 63, 2],
  [129, 127, 2],
  [133, 128, 5],
  [134, 132, 2],
  [255, 63, 2],
  [256, 255, 1],
  [6, 0, 6],
  [7, 0, 4],
  [7, 3, 2],
  [65, 0, 6],
  [193, 61, 6],
  [193, 127, 2],
].map(([total, offset, count]) => ({ total, offset, count, ...vector(total, offset, count) }));

emit({
  offset: 31,
  count: 2,
  hashes: hashes.slice(0, 127).map(hex),
  ...vector(127, 31, 2),
  boundaries,
});
