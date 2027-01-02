import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { emit, keccak, pair, uintLE } from "./reference.mjs";

const hash = (byte) => Buffer.alloc(32, byte);
const container = (fields) => {
  let chunks = Array.from({ length: 2 ** Math.ceil(Math.log2(fields.length)) }, (_, index) => {
    const chunk = Buffer.alloc(32);
    fields[index]?.copy(chunk);
    return chunk;
  });
  while (chunks.length > 1) {
    chunks = chunks.filter((_, i) => i % 2 === 0).map((left, i) => pair(left, chunks[2 * i + 1]));
  }
  return chunks[0];
};
const vector = (predicate, start, locator, self = false) => {
  const kind = self ? 1 : predicate ? 3 : 2;
  const price = self ? 0x0102030405060708n : predicate ? 0xffffffffffffffffn : 0n;
  const selector = locator.length ? 1 : 0;
  const u64 = (n) => uintLE(n, 8);
  const ctx = [
    hash(1),
    hash(5),
    uintLE(1, 4),
    Buffer.alloc(152),
    u64(9),
    u64(start - 1n),
    u64(start),
    u64(1),
    hash(3),
    u64(1048576),
  ];
  const branch = [
    u64(1),
    u64(2),
    u64(3),
    u64(4),
    Buffer.alloc(144),
    Buffer.alloc(44),
    Buffer.alloc(80),
    u64(start),
    Buffer.from([predicate]),
  ];
  const wire = Buffer.concat([
    ...ctx,
    uintLE(304, 4),
    u64(price),
    Buffer.from([Number(self)]),
    ...(self ? [hash(8)] : [...branch, uintLE(313, 4), Buffer.from([selector, ...locator])]),
  ]);
  const zeroContainer = (n) => container(Array(n).fill(hash(0)));
  ctx[3] = zeroContainer(7);
  branch.splice(4, 3, zeroContainer(6), zeroContainer(4), zeroContainer(4));
  const faultRoot = locator.length ? pair(uintLE(locator[0], 32), uintLE(locator[1], 32)) : hash(0);
  const production = self ? hash(8) : container([...branch, pair(faultRoot, uintLE(selector, 32))]);
  const root = container([container(ctx), pair(production, uintLE(Number(self), 32)), u64(price)]);
  const header = container([
    hash(5),
    uintLE(kind, 1),
    uintLE(9, 8),
    uintLE(start + 2n, 8),
    uintLE(start, 8),
    hash(6),
    hash(7),
    hash(4),
    root,
  ]);
  const domain = Buffer.alloc(32);
  domain.write("METIS_BLOCK_ID");
  return {
    kind,
    price,
    start,
    ssz: wire.toString("hex"),
    root: root.toString("hex"),
    block_id: keccak(Buffer.concat([header, domain])),
  };
};
const valid = [
  vector(0, 12n, []),
  vector(3, 0xfedcba9876543210n, [15, 7]),
  vector(0, 27n, [], true),
];
const [none, fault, validator] = valid.map(({ ssz }) => ssz);

// Keep both misplaced-price encodings at the same lengths as valid bodies.
// The Validator appends the price after its production. The signed NORMAL
// inserts it at byte 128 of BuildContext and moves the offset to byte 300.
const misplaced = uintLE(224, 8);
const appended = Buffer.concat([
  Buffer.alloc(292),
  uintLE(296, 4),
  Buffer.of(1),
  hash(0),
  misplaced,
]);
const signed = readFileSync(new URL("../normal.ssz", import.meta.url));
const replay = signed.subarray(signed.readUInt32LE(), signed.readUInt32LE(4));
const normal = replay.subarray(replay.readUInt32LE(185), replay.readUInt32LE(189));
const inserted = Buffer.concat([
  normal.subarray(0, 128),
  misplaced,
  normal.subarray(128, 292),
  uintLE(304, 4),
  normal.subarray(304),
]);
assert.equal(appended.length, 337);
assert.equal(inserted.length, 619);

emit({
  valid,
  invalid: {
    price_after_validator: appended.toString("hex"),
    price_in_context: inserted.toString("hex"),
    unpriced: none.slice(0, 584) + "28010000" + none.slice(608),
    truncated_price: validator.slice(0, 606),
    truncated: none.slice(0, -2),
    trailing_none: none + "00",
    unknown_selector: none.slice(0, -2) + "02",
    fixed_section_overlap: none.slice(0, 584) + "27010000" + none.slice(592),
    invalid_production: validator.slice(0, 608) + "02" + validator.slice(610),
    trailing_validator: validator + "00",
    empty_fault: fault.slice(0, -4),
    trailing_fault: fault + "00",
    wrong_fault_index: fault.slice(0, -4) + "1007",
    missing_fault: fault.slice(0, -6) + "00",
    unnecessary_fault: none.slice(0, -2) + "010f07",
  },
});
