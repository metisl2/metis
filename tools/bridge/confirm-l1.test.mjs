import assert from "node:assert/strict";
import test from "node:test";
import { setImmediate } from "node:timers/promises";
import { confirmL1 } from "./confirm-l1.mjs";

const receipt = { transactionHash: "0x01", blockHash: "0x02", status: "success" };

function confirm(submitted, observed) {
  const wallet = {
    getTransactionReceipt: async ({ hash }) => {
      assert.equal(hash, receipt.transactionHash);
      return submitted;
    },
  };
  const reader = {
    waitForTransactionReceipt: async ({ hash, checkReplacement, timeout }) => {
      assert.equal(hash, receipt.transactionHash);
      assert.equal(checkReplacement, false);
      assert.equal(timeout, 180_000);
      return observed;
    },
  };
  return confirmL1(wallet, reader, receipt.transactionHash);
}

test("neither EL receipt alone releases the next wallet transaction", async () => {
  for (const readerFirst of [true, false]) {
    const delayed = Promise.withResolvers();
    const pending = readerFirst
      ? confirm(delayed.promise, receipt)
      : confirm({ ...receipt }, delayed.promise);
    assert.equal(await Promise.race([pending, setImmediate("waiting")]), "waiting");
    delayed.resolve(readerFirst ? { ...receipt } : receipt);
    assert.equal(await pending, receipt);
  }
});

test("both ELs must confirm the same successful inclusion", async () => {
  for (const change of [
    { status: "reverted" },
    { blockHash: "0xff" },
    { transactionHash: "0xff" },
  ]) {
    const other = { ...receipt, ...change };
    await assert.rejects(confirm(other, receipt), assert.AssertionError);
    await assert.rejects(confirm(receipt, other), assert.AssertionError);
  }
  const missing = { ...receipt, blockHash: null };
  await assert.rejects(confirm(missing, missing), /Missing L1 inclusion block/);
});

test("a failed independent receipt wait stops the sequence", async () => {
  const reader = Promise.withResolvers();
  const pending = confirm(receipt, reader.promise);
  reader.reject(new Error("receipt timed out"));
  await assert.rejects(pending, /receipt timed out/);
});
