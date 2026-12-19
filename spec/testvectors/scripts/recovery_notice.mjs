import { emit, pair, uintLE } from "./reference.mjs";

const schema = [
  ["NetworkInstanceId", 32],
  ["H", 8],
  ["ParentConsensusBlockId", 32],
  ["AuctionId", 32],
  ["SelectionId", 32],
  ["RecoveryRound", 8],
  ["NoticeTime", 8],
  ["WindowStart", 8],
  ["RevealDeadline", 8],
  ["ReasonCode", 2],
];

export function encodeNotice(fields) {
  const parts = schema.map(([key, width]) =>
    width === 32 ? Buffer.from(fields[key]) : uintLE(fields[key], width),
  );
  let chunks = Array.from({ length: 16 }, (_, i) => {
    const chunk = Buffer.alloc(32);
    parts[i]?.copy(chunk);
    return chunk;
  });
  while (chunks.length > 1) {
    chunks = Array.from({ length: chunks.length / 2 }, (_, i) =>
      pair(chunks[2 * i], chunks[2 * i + 1]),
    );
  }
  return { ssz: Buffer.concat(parts).toString("hex"), root: chunks[0].toString("hex") };
}

function vector(name, scalars) {
  const numbers = scalars.values();
  const fields = Object.fromEntries(
    schema.map(([key, width], i) => [
      key,
      width === 32
        ? Array.from({ length: width }, (_, j) => (i * 19 + j) % 256)
        : numbers.next().value,
    ]),
  );
  return { name, fields, ...encodeNotice(fields) };
}

if (import.meta.main) {
  const high = 0xfedcba9876543210n;
  const max = (1n << 64n) - 1n;
  const valid = [
    vector("asymmetric", [high, 1, 256, 513, 1027, 0x0102]),
    vector("upper_bounds", [max, high, high + 1n, high + 2n, max, 65535]),
  ];
  const raw = valid[0].ssz;
  emit({
    valid,
    invalid: {
      empty: "",
      missing_reason_code: raw.slice(0, -4),
      truncated: raw.slice(0, -2),
      trailing_zero: raw + "00",
    },
  });
}
