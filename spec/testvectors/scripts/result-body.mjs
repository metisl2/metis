import { emit, keccak, pair, uintLE } from "./reference.mjs";

const hash = (byte) => Buffer.alloc(32, byte);
const container = (fields) => {
  let chunks = Array.from({ length: fields.length > 8 ? 16 : 8 }, (_, index) => {
    const chunk = Buffer.alloc(32);
    fields[index]?.copy(chunk);
    return chunk;
  });
  while (chunks.length > 1) {
    chunks = chunks.filter((_, i) => i % 2 === 0).map((left, i) => pair(left, chunks[2 * i + 1]));
  }
  return chunks[0];
};
const vector = (predicate, start, locator) => {
  const roots = [1, 2, 3, 4].map(hash);
  const kind = predicate ? 3 : 2;
  const selector = locator.length ? 1 : 0;
  const fields = [...roots, Buffer.from([predicate]), uintLE(start, 8)];
  const faultRoot = locator.length ? pair(uintLE(locator[0], 32), uintLE(locator[1], 32)) : hash(0);
  const root = container([...fields, pair(faultRoot, uintLE(selector, 32))]);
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
    start,
    ssz: Buffer.concat([...fields, uintLE(141, 4), Buffer.from([selector, ...locator])]).toString(
      "hex",
    ),
    root: root.toString("hex"),
    block_id: keccak(Buffer.concat([header, domain])),
  };
};
const valid = [vector(0, 12n, []), vector(3, 0xfedcba9876543210n, [15, 7])];
const [none, fault] = valid.map(({ ssz }) => ssz);
emit({
  valid,
  invalid: {
    truncated: none.slice(0, -2),
    trailing_none: none + "00",
    unknown_selector: none.slice(0, -2) + "02",
    fixed_section_overlap: none.slice(0, 274) + "8c00000000",
    empty_fault: fault.slice(0, -4),
    trailing_fault: fault + "00",
    wrong_fault_index: fault.slice(0, -4) + "1007",
    missing_fault: fault.slice(0, -6) + "00",
    unnecessary_fault: none.slice(0, -2) + "010f07",
  },
});
