import { emit, pair, readVector, uintLE } from "./reference.mjs";

const [first, second] = readVector("recovery_notice.json").valid;
const signatureLimit = 65536;
const chunkLimit = signatureLimit / 32;
const sequence = (length) => Buffer.from(Array.from({ length }, (_, i) => i));
function vector(name, notice, signature) {
  const offset = uintLE(notice.ssz.length / 2 + 4, 4);
  const padded = Buffer.alloc(signatureLimit);
  signature.copy(padded);
  let chunks = Array.from({ length: chunkLimit }, (_, i) => padded.subarray(32 * i, 32 * (i + 1)));
  while (chunks.length > 1) {
    chunks = chunks.filter((_, i) => i % 2 === 0).map((left, i) => pair(left, chunks[2 * i + 1]));
  }
  const dataRoot = chunks[0];
  const root = pair(Buffer.from(notice.root, "hex"), pair(dataRoot, uintLE(signature.length, 32)));
  const hex = signature.toString("hex");
  return {
    name,
    notice_ssz: notice.ssz,
    signature: hex,
    ssz: notice.ssz + offset.toString("hex") + hex,
    root: root.toString("hex"),
  };
}

const chunk = sequence(32);
const valid = [
  vector("empty", first, Buffer.alloc(0)),
  vector("one_chunk", first, chunk),
  vector("trailing_zero", first, Buffer.concat([chunk, Buffer.alloc(1)])),
  vector("changed_notice", second, chunk),
  vector("at_limit", first, sequence(signatureLimit)),
];
const fixed = first.ssz.length / 2 + 4;
const wire = (offset, tail) => first.ssz + uintLE(offset, 4).toString("hex") + tail;
emit({
  valid,
  invalid: {
    short_offset: { ssz: wire(fixed, "").slice(0, -2), reason: "truncated" },
    inside_fixed: { ssz: wire(fixed - 1, chunk.toString("hex")), reason: "offset" },
    gap: { ssz: wire(fixed + 1, "00" + chunk.toString("hex")), reason: "offset" },
    past_end: { ssz: wire(fixed + 1, ""), reason: "offset" },
    over_limit: {
      ssz: wire(fixed, sequence(signatureLimit + 1).toString("hex")),
      reason: "signature_limit",
    },
  },
});
