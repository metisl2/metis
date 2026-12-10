import { emit, pair, readVector, uintLE } from "./reference.mjs";

const signed = readVector("signed_recovery_notice.json");
const notices = Object.fromEntries(signed.valid.map((v) => [v.name, v]));
function vector(name, round, signedNotice) {
  const selector = Number(Boolean(signedNotice));
  const root = signedNotice ? Buffer.from(signedNotice.root, "hex") : Buffer.alloc(32);
  const optionRoot = pair(root, uintLE(selector, 32));
  const notice = signedNotice?.ssz ?? "";
  const fixed = Buffer.concat([uintLE(round, 8), uintLE(12, 4), Buffer.from([selector])]);
  return {
    name,
    round,
    notice,
    ssz: fixed.toString("hex") + notice,
    root: pair(uintLE(round, 32), optionRoot).toString("hex"),
  };
}

const valid = [
  vector("original", 0),
  vector("first", 1, notices.one_chunk),
  vector("different_signature", 1, notices.trailing_zero),
  vector("later", 0xfedcba9876543210n, notices.changed_notice),
];
const invalid_pairs = [
  vector("missing", 1),
  vector("unexpected", 0, notices.one_chunk),
  vector("wrong_round", 2, notices.one_chunk),
].map(({ root: _root, ...fields }) => fields);
const original = valid[0].ssz;
const positive = valid[1].ssz;
const withOffset = (offset, payload) =>
  original.slice(0, 16) + uintLE(offset, 4).toString("hex") + payload;
const invalid_wire = {
  truncated_offset: { ssz: original.slice(0, 22), reason: "truncated" },
  inside_fixed: { ssz: withOffset(11, "00"), reason: "offset" },
  gap: { ssz: withOffset(13, "0000"), reason: "offset" },
  past_end: { ssz: withOffset(14, "00"), reason: "offset" },
  missing_selector: { ssz: original.slice(0, 24), reason: "missing_selector" },
  unknown_selector: { ssz: original.slice(0, 24) + "02", reason: "unknown_selector" },
  none_with_payload: { ssz: original + "00", reason: "trailing" },
  some_without_payload: { ssz: positive.slice(0, 26), reason: "truncated" },
  bad_signed_offset: { ssz: positive.slice(0, 26) + signed.invalid.gap.ssz, reason: "offset" },
  two_notices: { ssz: positive + notices.at_limit.ssz, reason: "signature_limit" },
};
emit({ valid, invalid_pairs, invalid_wire });
