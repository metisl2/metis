import { emit, keccak, uintLE } from "./reference.mjs";

function domain(label) {
  const out = Buffer.alloc(32);
  out.write(label);
  return out;
}
function descriptor(kind, original) {
  const bytes = Buffer.from(original, "hex");
  const digest = keccak(Buffer.concat([domain("METIS_OBJECT"), bytes]));
  return Buffer.concat([
    uintLE(kind, 2),
    uintLE(1, 2),
    uintLE(bytes.length, 8),
    Buffer.from(digest, "hex"),
  ]);
}
const auction = Buffer.from(Array.from({ length: 32 }, (_, i) => i));
// Payload commitments cover the exact object bytes, including historical
// encodings that are no longer valid CandidateInput values.
const empty = "01000000000000001000000010000000";
const reveal = Buffer.concat([uintLE(7, 8), uintLE(1, 2), Buffer.alloc(64)]);
const inputs = [
  ["000102ff00", []],
  ["000102ff00", ["ff", "0011"]],
  ["000102ff00", ["0011", "ff"]],
  [empty, []],
  ["010000000000000010000000150000000400000001", []],
  ["0100000000000000100000001b0000000800000009000000010203", []],
  [empty + reveal.toString("hex"), []],
];
emit(
  inputs.map(([candidate, sidecars]) => {
    const payload = Buffer.concat([
      domain("METIS_PAYLOAD_INPUT"),
      auction,
      descriptor(1, candidate),
      uintLE(sidecars.length, 8),
      ...sidecars.map((bytes) => descriptor(2, bytes)),
    ]);
    return { auction: auction.toString("hex"), candidate, sidecars, commitment: keccak(payload) };
  }),
);
