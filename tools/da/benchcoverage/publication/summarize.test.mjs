import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { checkReceipt, costs } from "./summarize.mjs";

const vector = (name) =>
  JSON.parse(
    readFileSync(new URL(`../../../../spec/testvectors/da/${name}.json`, import.meta.url)),
  );
const { hashes, cases } = vector("merkle-group");
const { publications } = vector("manifest-abi");
const registered = "0x38730cf6c4e8602cd3f6b76b5f4264af8471233dc5fe864821bc615b962d72d8";
const published = "0x44c207bde63c45d62caa42243d893ad84f973408cf3ebad54bca32556f184cda";
const registry = `0x${"12".repeat(20)}`;
const word = (n) => n.toString(16).padStart(64, "0");

function inclusion(total, group, data, bitmap, register) {
  const { batchID, abi } = publications.find((row) => row.total === total);
  const { offset, count, proof, root } = cases.find(
    (v) => v.total === total && v.groupIndex === group,
  );
  const identity = {
    transactionHash: `0x${word(group + 1)}`,
    blockHash: `0x${word(register ? 100 : 101)}`,
  };
  const log = (topic, data) => ({
    ...identity,
    removed: false,
    address: registry,
    topics: [topic, batchID],
    data,
  });
  const logs = [log(published, `0x${word(group)}`)];
  if (register) logs.unshift(log(registered, abi));
  return {
    BatchID: batchID,
    Root: root,
    Registry: registry,
    Sender: `0x${"34".repeat(20)}`,
    Nonce: group,
    Offset: offset,
    Count: count,
    Hashes: hashes.slice(offset, offset + count),
    Proof: [...proof],
    Data: data,
    Bitmap: bitmap,
    ZeroBytes: Buffer.from(data.slice(2), "hex").filter((b) => b === 0).length,
    Receipt: {
      type: "0x3",
      status: "0x1",
      ...identity,
      gasUsed: "0x10000",
      blobGasUsed: count === 4 ? "0x80000" : "0xc0000",
      logs,
    },
  };
}

test("the final Compact call binds the group proof, status and bit 255", () => {
  const { compact } = publications.find((row) => row.total === 256);
  const row = inclusion(256, 42, compact, "f".repeat(64), false);
  const check = () =>
    checkReceipt(row, {
      scheme: "C",
      scenario: "normal",
      ordered: hashes,
      index: 42,
      prior: (1n << 252n) - 1n,
    });
  const { bitmap, metrics } = check();
  assert.equal(bitmap, (1n << 256n) - 1n);
  assert.equal(metrics.nodes, 3);
  assert.equal(metrics.bytes, 228);
  assert.equal(metrics.registrationDataGas, 0);
  assert.equal(metrics.publicationDataGas, 256);
  row.Bitmap = "7" + "f".repeat(63);
  assert.throws(check, /bitmap at 42/);
  row.Bitmap = "f".repeat(64);
  row.Receipt.status = "0x0";
  assert.throws(check, /0x1/);
  row.Receipt.status = "0x1";
  for (const value of ["10000", true, ["0x10000"]]) {
    row.Receipt.gasUsed = value;
    assert.throws(check, /gasUsed/);
  }
  row.Receipt.gasUsed = "0x10000";
  row.Receipt.blobGasUsed = 524288;
  assert.throws(check, /blobGasUsed/);
  row.Receipt.blobGasUsed = "0x80000";
  row.Proof.reverse();
  assert.throws(check, assert.AssertionError);
});

test("legacy registration charges the dynamic ABI header and both extent words", () => {
  const { abi, full } = publications.find((row) => row.total === 193);
  const row = inclusion(193, 0, full, "3f", true);
  const [registration, publication] = row.Receipt.logs;
  registration.topics[0] = "0xfd1c057f9153ed68fab30ea866c76b2fe3cbb3530a232982f8de0410a9c5f845";
  registration.data = "0x" + word(32) + word(256) + abi.slice(2);
  publication.topics[0] = "0x903aabc8d743e961babce11cc62a667d04baa0c6b443455b53efa09b88a70227";
  publication.data = "0x" + word(0) + word(6);
  const check = () =>
    checkReceipt(row, {
      scheme: "A",
      scenario: "normal",
      ordered: hashes.slice(0, 193),
      index: 0,
      prior: 0n,
    });
  const { metrics } = check();
  assert.equal(metrics.registrationDataGas, 2560);
  assert.equal(metrics.publicationDataGas, 512);
  registration.data = abi;
  assert.throws(check, assert.AssertionError);
});

test("reorg charges only the canonical registration and checks the frozen continuation", () => {
  const { abi, full } = publications.find((row) => row.total === 193);
  const { proof } = cases.find((row) => row.total === 193 && row.groupIndex === 1);
  const next = `0xd1951ee2${abi.slice(2)}${word(1)}${word(320)}${word(6)}${proof.map((h) => h.slice(2)).join("")}`;
  const items = [
    inclusion(193, 0, full, "3f", true),
    inclusion(193, 1, next, "fff", false),
    inclusion(193, 1, next, "fc0", true),
  ];
  items[2].Receipt.gasUsed = "0x20000";
  const report = () => costs(items, "C", "reorg", hashes.slice(0, 193));
  const { totals, details } = report();
  assert.deepEqual(
    details.map((row) => row.slice(3, 5)),
    [
      ["registration", "False"],
      ["fullContinuation", "False"],
      ["registration", "True"],
    ],
  );
  assert.equal(totals.txs, 1);
  assert.equal(totals.total, 131072);
  assert.equal(totals.blob, 786432);
  assert.equal(totals.registrationDataGas, 2048);
  assert.equal(totals.publicationDataGas, 256);
  const registration = items[2].Receipt.logs[0];
  items[2].Receipt.logs[0] = items[0].Receipt.logs[0];
  assert.throws(report, /transactionHash/);
  items[2].Receipt.logs[0] = { ...registration, blockHash: items[1].Receipt.blockHash };
  assert.throws(report, /blockHash/);
  items[2].Receipt.logs[0] = { ...registration, removed: true };
  assert.throws(report, /removed/);
  items[2].Receipt.logs[0] = registration;
  items[2].Receipt.transactionHash = items[0].Receipt.transactionHash;
  for (const log of items[2].Receipt.logs) log.transactionHash = items[2].Receipt.transactionHash;
  assert.throws(report, assert.AssertionError);
  items[2].Receipt.transactionHash = items[1].Receipt.transactionHash;
  for (const log of items[2].Receipt.logs) log.transactionHash = items[2].Receipt.transactionHash;
  items[2].Nonce++;
  assert.throws(report, /Nonce/);
});

test("a failed Compact call remains in the details with no successful costs", () => {
  const { compact } = publications.find((row) => row.total === 193);
  const { proof } = cases.find((row) => row.total === 193 && row.groupIndex === 1);
  const data = `${compact.slice(0, 74)}${word(0xc100000001n)}${word(96)}${word(6)}${proof.map((h) => h.slice(2)).join("")}`;
  const row = inclusion(193, 1, data, "0", false);
  row.Receipt.status = "0x0";
  row.Receipt.logs = [];
  const { totals, details } = costs([row], "C", "missing", hashes.slice(0, 193));
  assert.equal(details[0][3], "failedCompact");
  assert.deepEqual(details[0].slice(-2), [0, 0]);
  assert.ok(Object.values(totals).every((n) => n === 0));
  for (const key of ["BatchID", "Root"]) {
    const changed = { ...row };
    delete changed[key];
    assert.throws(() => costs([changed], "C", "missing", hashes.slice(0, 193)), new RegExp(key));
  }
});
