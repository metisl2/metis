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

test("confirmation waits for both EL receipts in either arrival order", async () => {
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

test("receipt failures identify the submitted hash and the affected EL", async () => {
  for (const [change, reason] of [
    [{ status: "reverted" }, "reverted"],
    [{ transactionHash: "0xff" }, "0xff"],
    [{ blockHash: null }, "Missing L1 inclusion block"],
  ]) {
    const other = { ...receipt, ...change };
    for (const [el, submitted, observed] of [
      ["el0", other, receipt],
      ["el1", receipt, other],
    ]) {
      await assert.rejects(confirm(submitted, observed), (error) => {
        assert(error instanceof assert.AssertionError);
        for (const detail of [receipt.transactionHash, el, reason])
          assert(error.message.includes(detail));
        return true;
      });
    }
  }
  const missing = { ...receipt, blockHash: null };
  await assert.rejects(confirm(missing, missing), /Missing L1 inclusion block/);
  const fork = { ...receipt, blockHash: "0xff" };
  for (const args of [
    [fork, receipt],
    [receipt, fork],
  ]) {
    await assert.rejects(confirm(...args), (error) => {
      assert(error instanceof assert.AssertionError);
      for (const detail of [
        "el0",
        "el1",
        receipt.transactionHash,
        receipt.blockHash,
        fork.blockHash,
      ])
        assert(error.message.includes(detail));
      return true;
    });
  }
});

test("a failed independent receipt wait preserves the cause and transaction", async () => {
  const reader = Promise.withResolvers();
  const pending = confirm(receipt, reader.promise);
  const cause = new Error("receipt timed out");
  reader.reject(cause);
  await assert.rejects(pending, (error) => {
    assert.equal(error.cause, cause);
    assert.match(error.message, /el1/);
    assert.match(error.message, /receipt timed out/);
    assert(error.message.includes(receipt.transactionHash));
    return true;
  });
});
