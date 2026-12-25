import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { zeroAddress, zeroHash } from "viem";

import { executionSummary, messageStatus } from "./bridge-message.mjs";

test("the deposit summary separates asset cancellations from successful deliveries", () => {
  const logs = [1, 1, 1, 1, 2].map((status, i) => ({
    eventName: status === 1 ? "MessageExecuted" : "AssetCancelled",
    args: { messageId: i, reason: status },
    transactionHash: zeroHash,
  }));
  assert.deepEqual(executionSummary(logs), {
    succeeded: 4,
    cancelled: 1,
    lastMessage: 4,
    lastStatus: 2,
    transaction: zeroHash,
  });
});

const vectors = JSON.parse(
  readFileSync(new URL("../../spec/testvectors/bridge/asset.json", import.meta.url)),
);

for (const v of vectors) {
  const inbound = v.descriptor.direction === 0;
  test(`status distinguishes retirement from ordinary ${inbound ? "deposit" : "withdrawal"} delivery`, async () => {
    const net = { instance: { domain: v.sourceDomain }, outbox: zeroAddress, fromBlock: 1 };
    const log = {
      transactionHash: zeroHash,
      blockNumber: 7n,
      address: net.outbox,
      ...v.event,
    };

    const source = {
      getBlockNumber: async () => log.blockNumber,
      getLogs: async () => [log],
      getTransactionReceipt: async () => ({ status: "success", logs: [log] }),
    };
    let cutoff = 0n;
    const target = {
      getBlockNumber: source.getBlockNumber,
      getLogs: async () => [],
      getBlock: async () => ({ hash: zeroHash }),
      async readContract({ functionName }) {
        if (functionName === "latest") return { blockNumber: log.blockNumber };
        if (functionName === "result") return [4, 0n];
        if (functionName === "receiveRoute") return cutoff ? [2, cutoff] : [1, 0n];
        throw Error("unexpected read " + functionName);
      },
    };
    const read = () =>
      messageStatus(
        v.messageID,
        { l1: net, l2: net },
        inbound ? source : target,
        inbound ? target : source,
        0n,
      );
    assert.equal((await read()).stage, "message-disabled");
    cutoff = BigInt(v.message.sourceNonce) + 1n;
    const result = await read();
    assert.equal(result.retirement, true);
    assert.equal(result.stage, inbound ? "waiting-for-retirement" : "waiting-for-settlement");
  });
}
