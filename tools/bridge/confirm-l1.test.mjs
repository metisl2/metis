import assert from "node:assert/strict";
import test from "node:test";
import { setImmediate } from "node:timers/promises";
import { createPublicClient, createWalletClient, custom, keccak256 } from "viem";
import { confirmL1, sendSignedL1 } from "./confirm-l1.mjs";

const receipt = { transactionHash: "0x01", blockHash: "0x02", status: "success" };

function confirm(submitted, observed, refreshed = observed) {
  const wallet = {
    request: async ({ method, params }) => {
      assert.equal(method, "eth_getTransactionReceipt");
      assert.deepEqual(params, [receipt.transactionHash]);
      const result = await submitted;
      return { ...result, status: result.status === "success" ? "0x1" : "0x0" };
    },
  };
  const reader = {
    getTransactionReceipt: async ({ hash }) => {
      assert.equal(hash, receipt.transactionHash);
      return refreshed;
    },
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

test("confirmation uses the current reader receipt and rejects a changed status or fork", async () => {
  const current = { ...receipt };
  assert.equal(await confirm(receipt, receipt, current), current);
  await assert.rejects(
    confirm(receipt, receipt, { ...receipt, status: "reverted" }),
    /el1.*reverted/,
  );
  await assert.rejects(
    confirm(receipt, receipt, { ...receipt, blockHash: "0xff" }),
    /disagree on inclusion/,
  );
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

test("a saved transaction is broadcast only if both ELs report it missing", async () => {
  const raw = "0x1234";
  const hash = keccak256(raw);
  const known = { hash, blockHash: receipt.blockHash };
  const unavailable = new Error("RPC unavailable");
  for (const [el0, el1, expected] of [
    [known, null, "reuse"],
    [known, unavailable, "reuse"],
    [{ hash, blockHash: null }, null, "reuse"],
    [null, known, "reuse"],
    [null, null, "send"],
    [unavailable, null, "stop"],
    [null, unavailable, "stop"],
  ]) {
    const sent = [];
    const transport = (transaction) =>
      custom(
        {
          async request({ method, params }) {
            if (method === "eth_sendRawTransaction") {
              sent.push(params[0]);
              return hash;
            }
            assert.deepEqual(params, [hash]);
            if (method === "eth_getTransactionByHash") {
              if (transaction === unavailable) throw unavailable;
              return transaction;
            }
            assert.equal(method, "eth_getTransactionReceipt");
            return { transactionHash: hash, blockHash: receipt.blockHash, status: "0x1" };
          },
        },
        { retryCount: 0 },
      );
    const wallet = createWalletClient({ transport: transport(el0) });
    const reader = createPublicClient({ transport: transport(el1) });
    const pending = sendSignedL1(wallet, reader, raw);
    if (expected === "stop") await assert.rejects(pending, /RPC unavailable/);
    else assert.equal((await pending).transactionHash, hash);
    assert.deepEqual(sent, expected === "send" ? [raw] : []);
  }
});
