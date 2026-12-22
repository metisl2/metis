import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { encodeAbiParameters, encodeEventTopics, zeroAddress, zeroHash } from "viem";
import { messageAppended } from "@metisl2/sdk/wallet";
import { executionSummary, messageStatus } from "./bridge-message.mjs";

test("the deposit summary separates failed executions from successful deliveries", () => {
  const logs = [1, 1, 1, 1, 2].map((status, i) => ({
    args: { messageID: i, status },
    transactionHash: zeroHash,
  }));
  assert.deepEqual(executionSummary(logs), {
    succeeded: 4,
    failed: 1,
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
      topics: encodeEventTopics({
        abi: [messageAppended],
        eventName: "MessageAppended",
        args: {
          messageID: v.messageID,
          sourceDomain: v.sourceDomain,
          sourceNonce: BigInt(v.message.sourceNonce),
        },
      }),
      data: encodeAbiParameters([{ type: "bytes" }], [v.canonical]),
    };
    const source = {
      getBlockNumber: async () => log.blockNumber,
      getLogs: async () => [log],
      getTransactionReceipt: async () => ({ status: "success", logs: [log] }),
    };
    let cutoff = BigInt(v.message.sourceNonce);
    const target = {
      getBlockNumber: source.getBlockNumber,
      getLogs: async () => [],
      getBlock: async () => ({ hash: zeroHash }),
      async readContract({ functionName }) {
        if (functionName === "latest") return { blockNumber: log.blockNumber };
        if (functionName === "messageStatus") return 3;
        if (functionName === "retirementCutoff") return cutoff;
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
    cutoff++;
    const result = await read();
    assert.equal(result.retirement, true);
    assert.equal(result.stage, inbound ? "waiting-for-retirement" : "waiting-for-settlement");
  });
}
