import assert from "node:assert/strict";
import test from "node:test";
import { setImmediate } from "node:timers/promises";
import { confirmL1 } from "./confirm-l1.mjs";

const receipt = { transactionHash: "0x01", blockHash: "0x02", status: "success" };
const reader = { waitForTransactionReceipt: async () => receipt };

test("a reader receipt alone cannot release the next wallet transaction", async () => {
  const submitted = Promise.withResolvers();
  const wallet = {
    getTransactionReceipt: ({ hash }) => {
      assert.equal(hash, receipt.transactionHash);
      return submitted.promise;
    },
  };
  const pending = confirmL1(wallet, reader, receipt.transactionHash);
  assert.equal(await Promise.race([pending, setImmediate("waiting")]), "waiting");
  submitted.resolve({ ...receipt });
  assert.equal(await pending, receipt);
});

test("both ELs must confirm the same successful inclusion", async () => {
  for (const change of [
    { status: "reverted" },
    { blockHash: "0xff" },
    { transactionHash: "0xff" },
  ]) {
    const wallet = { getTransactionReceipt: async () => ({ ...receipt, ...change }) };
    await assert.rejects(confirmL1(wallet, reader, receipt.transactionHash), assert.AssertionError);
  }
});
