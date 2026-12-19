import { emit, keccak, pair, uintLE } from "./reference.mjs";

const hash = (index) => Buffer.alloc(32, index);
const fields = [
  hash(1), // NetworkInstanceID
  Buffer.from([2]), // NO_REVEAL
  ...[3, 6, 5].map((n) => uintLE(n, 8)), // H, T_cons, T_exec
  ...[7, 9, 11, 12].map(hash), // parent ID, CL root, EL hash, body root
];
let chunks = Array.from({ length: 16 }, (_, i) => {
  const chunk = Buffer.alloc(32);
  fields[i]?.copy(chunk);
  return chunk;
});
while (chunks.length > 1) {
  chunks = chunks.filter((_, i) => i % 2 === 0).map((left, i) => pair(left, chunks[2 * i + 1]));
}
const [root] = chunks;
const digest = (tag) => {
  const domain = Buffer.alloc(32);
  domain.write(tag);
  return keccak(Buffer.concat([root, domain]));
};
emit({
  ssz: Buffer.concat(fields).toString("hex"),
  header_root: root.toString("hex"),
  block_id: digest("METIS_BLOCK_ID"),
  sign_digest: digest("METIS_BLOCK_SIGN"),
});
