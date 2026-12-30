import assert from "node:assert/strict";

const groupBytes = 4 * 32;
const groupPayload = 127;
export const blobBytes = 4096 * 32;
const blobPayloadBytes = (blobBytes / groupBytes) * groupPayload;

// Manifest encodedLength is a uint64. Bound it before converting to Number.
export function blobCount(encodedLength) {
  assert.ok(encodedLength > 0n && encodedLength <= BigInt(256 * blobPayloadBytes));
  return Math.ceil(Number(encodedLength) / blobPayloadBytes);
}

// Independently decode the single Blob in the finalized Gloas fixture.
// The Manifest supplies the length. There is no special first group.
export function unpackBlob(blob, length) {
  assert.equal(blob.length, blobBytes);
  assert.ok(Number.isInteger(length) && length > 0 && length <= blobPayloadBytes);
  const groups = Math.ceil(length / groupPayload);
  const end = groups * groupBytes;
  assert.ok(
    blob.subarray(end).every((byte) => byte === 0),
    "nonzero blob padding",
  );
  const payload = Buffer.alloc(groups * groupPayload);
  for (let i = 0, j = 0; i < end; i += groupBytes, j += groupPayload) {
    const a = blob[i];
    const b = blob[i + 32];
    const c = blob[i + 64];
    const d = blob[i + 96];
    assert.ok(((a | b | c | d) & 0xc0) === 0, "invalid blob element");
    blob.copy(payload, j, i + 1, i + 32);
    payload[j + 31] = a | ((b & 0x30) << 2);
    blob.copy(payload, j + 32, i + 33, i + 64);
    payload[j + 63] = (b & 15) | ((d & 15) << 4);
    blob.copy(payload, j + 64, i + 65, i + 96);
    payload[j + 95] = c | ((d & 0x30) << 2);
    blob.copy(payload, j + 96, i + 97, i + 128);
  }
  assert.ok(
    payload.subarray(length).every((byte) => byte === 0),
    "nonzero blob padding",
  );
  return payload.subarray(0, length);
}
