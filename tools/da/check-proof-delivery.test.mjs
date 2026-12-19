import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { decodeSignatureJournal } from "./check-proof-delivery.mjs";

test("joint proof delivery reads the shared SignaturePublicValues journal exactly", () => {
  const { values, journal } = JSON.parse(
    readFileSync(
      new URL("../../spec/testvectors/da/signature-public-values.json", import.meta.url),
    ),
  );
  const bytes = Buffer.from(journal.slice(2), "hex");
  assert.deepEqual(decodeSignatureJournal(bytes), {
    ...values,
    StartHeight: BigInt(values.StartHeight),
    EndHeight: BigInt(values.EndHeight),
  });
  assert.throws(() => decodeSignatureJournal(Buffer.concat([bytes, Buffer.alloc(1)])));
  assert.throws(() => decodeSignatureJournal(bytes.subarray(0, -1)));
});
