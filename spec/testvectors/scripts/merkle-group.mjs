import assert from "node:assert/strict";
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

function vector(total, groupIndex) {
  const offset = groupIndex * 6;
  const count = Math.min(6, total - offset);
  let level = Array.from({ length: Math.ceil(total / 6) }, (_, i) =>
    digest(domain("GROUP"), word(i), ...hashes.slice(i * 6, Math.min(total, i * 6 + 6))),
  );
  const leaf = hex(level[groupIndex]);
  const proof = [];
  let i = groupIndex;
  while (level.length > 1) {
    if (level[i ^ 1]) proof.push(hex(level[i ^ 1]));
    const next = [];
    for (let j = 0; j < level.length; j += 2) {
      next.push(level[j + 1] ? digest(domain("NODE"), level[j], level[j + 1]) : level[j]);
    }
    level = next;
    i >>= 1;
  }
  return {
    total,
    groupIndex,
    offset,
    count,
    leaf,
    proof,
    root: hex(digest(domain("ROOT"), word(total), level[0])),
  };
}

// Count omitted siblings independently of hashing. In A a proof opens
// the entire Blob interval. In C it opens one group leaf.
function omitted(width, first, end) {
  let nodes = 0;
  while (width > 1) {
    if (first % 2) nodes++;
    if (end % 2 && end < width) nodes++;
    first = Math.floor(first / 2);
    end = Math.ceil(end / 2);
    width = Math.ceil(width / 2);
  }
  return nodes;
}

const delta = { shorter: 0, equal: 0, longer: 0 };
const lengths = Array(7).fill(0);
for (let n = 1; n <= 256; n++) {
  const groups = Math.ceil(n / 6);
  let before = 0,
    after = 0;
  for (let g = 0; g < groups; g++) {
    const a = omitted(n, g * 6, Math.min(n, g * 6 + 6));
    const c = omitted(groups, g, g + 1);
    assert(c <= a + 1);
    delta[c < a ? "shorter" : c === a ? "equal" : "longer"]++;
    lengths[c]++;
    before += a;
    after += c;
  }
  assert(n <= 6 ? before === 0 && after === 0 : after < before);
}
assert.deepEqual(delta, { shorter: 3952, equal: 1580, longer: 58 });
assert.deepEqual(lengths, [6, 42, 138, 334, 842, 2180, 2048]);

const cases = [];
for (const total of [
  1, 2, 3, 4, 5, 6, 7, 9, 11, 12, 13, 14, 19, 31, 65, 67, 127, 133, 193, 251, 252, 253, 254, 255,
  256,
]) {
  const last = Math.ceil(total / 6) - 1;
  for (const g of new Set([0, Math.min(1, last), last >> 1, last])) cases.push(vector(total, g));
}
emit({ hashes: hashes.map(hex), cases });
