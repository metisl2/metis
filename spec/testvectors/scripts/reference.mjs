import { keccak256 } from "viem";
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";

export function readVector(name) {
  return JSON.parse(
    readFileSync(new URL(`../${name}`, import.meta.url), "utf8"),
    (_, value, context) =>
      typeof value === "number" && !Number.isSafeInteger(value) ? BigInt(context.source) : value,
  );
}

export function emit(value) {
  console.log(
    JSON.stringify(
      value,
      (_, item) => (typeof item === "bigint" ? JSON.rawJSON(item.toString()) : item),
      2,
    ),
  );
}

// The first two SSZ offsets in a signed Record delimit its ReplayRecord.
export function replayRecord(signed) {
  return signed.subarray(signed.readUInt32LE(0), signed.readUInt32LE(4));
}

export function uintLE(value, width) {
  const bytes = Buffer.alloc(width);
  if (width >= 8) bytes.writeBigUInt64LE(BigInt(value));
  else bytes.writeUIntLE(Number(value), 0, width);
  return bytes;
}

export function pair(left, right) {
  return createHash("sha256").update(left).update(right).digest();
}

export function keccak(bytes) {
  return keccak256(bytes).slice(2);
}
