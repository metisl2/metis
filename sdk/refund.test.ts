import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import {
  decodeFunctionData,
  encodeAbiParameters,
  parseAbiParameters,
  toHex,
  zeroHash,
  type Hash,
  type Hex,
  type PublicClient,
} from "viem";
import { messageView } from "./delivery.ts";
import { messageStatusSlot } from "./bridge.ts";
import { parseWalletMessage } from "./wallet.ts";
import { prepareRefund, ethereumRefund, metisRefund, type RefundRoute } from "./refund.ts";

const vectors = JSON.parse(
  readFileSync(new URL("../spec/testvectors/bridge/asset.json", import.meta.url), "utf8"),
);
const word = (n: number) => toHex(n, { size: 32 }),
  address = (n: number) => toHex(n, { size: 20 });
for (const v of vectors) {
  const direction = v.descriptor.direction ? "m2e" : "e2m";
  const inbound = direction === "e2m";
  test(direction + " refunds prove only the remote result at an authenticated block", async () => {
    const messageID: Hash = v.messageID;
    const sourceDispatcher = address(11),
      targetDispatcher = address(12),
      sourceOutbox = address(13);
    const acceptedID = word(31),
      originID = word(32),
      hash = word(2),
      stateRoot = word(3),
      sourceHash = word(1);
    const original = parseWalletMessage(v.canonical, {
      domain: v.sourceDomain,
      direction,
      nonce: 7n,
    });
    assert.equal(original.kind, "asset");
    const nonce = 7n,
      sourceSender = original.sourceSender;
    const key = messageStatusSlot(messageID);
    let debit = 1,
      code = 2,
      cutoff = 0n,
      closed = 0n,
      missing = false,
      bad = false,
      duplicate = false,
      simulated = 0;
    let mismatch = false;
    const source = {
      getBlock: async () => ({ hash: sourceHash, number: 2000n }),
      readContract: async ({ address, blockHash, requireCanonical, functionName, args }: any) => {
        assert.equal(blockHash, sourceHash);
        assert(requireCanonical);
        switch (functionName) {
          case "debit":
            assert.equal(address, sourceOutbox);
            assert.deepEqual(args, [messageID]);
            return debit;
          case "sendRoute":
            assert.deepEqual(args, [v.sourceDomain, original.asset.mappingCommitment]);
            return [2, closed];
          case "latestAcceptedHeight":
            return 17n;
          case "readAcceptedRecord":
            assert.deepEqual(args, [17n]);
            return [
              {
                postAnchor: {
                  executionBlockHash: hash,
                  executionStateRoot: stateRoot,
                  consensusHeight: 17n,
                },
              },
              acceptedID,
            ];
          case "identity":
            return originID;
          case "latest":
            return {};
          case "getOrigin":
            assert.deepEqual(args, [originID]);
            return { blockHash: hash, stateRoot };
          default:
            assert.fail(functionName);
        }
      },
      getLogs: async ({ fromBlock, toBlock, args, address }: any) => {
        assert.equal(address, sourceOutbox);
        assert.deepEqual(args, { messageID });
        if (toBlock === 2000n) return [];
        assert.equal(fromBlock, 0n);
        const log = {
          args: {
            messageID,
            nonce,
            sourceSender,
            messageType: 1,
            payload: v.payload,
            feeVersion: 1n,
            feeAmount: 0n,
          },
        };
        return duplicate ? [log, log] : [log];
      },
      call: async ({ to, data, blockHash, requireCanonical }: any) => {
        assert.equal(to, sourceDispatcher);
        assert.equal(blockHash, sourceHash);
        assert(requireCanonical);
        const fn = decodeFunctionData({ abi: inbound ? ethereumRefund : metisRefund, data });
        const opening = { account: ["0x23"], value: ["0x45"] };
        assert.equal(fn.functionName, "refundAsset");
        assert.deepEqual(fn.args, [
          nonce,
          sourceSender,
          original.asset,
          ...(inbound ? [17n, acceptedID] : [originID]),
          opening,
        ]);
        simulated++;
      },
    } as unknown as PublicClient;
    const target = {
      getBlock: async ({ blockHash = hash }: any = {}) => {
        assert.equal(blockHash, hash);
        return { number: 128n, hash, stateRoot: mismatch ? zeroHash : stateRoot };
      },
      readContract: async ({ blockHash, requireCanonical, address, args, functionName }: any) => {
        assert.equal(blockHash, hash);
        assert(requireCanonical);
        assert.equal(address, targetDispatcher);
        assert.deepEqual(args, [messageID]);
        assert.equal(functionName, "result");
        return [code, cutoff];
      },
      getProof: async ({ blockHash, requireCanonical, address, storageKeys }: any) => {
        assert.equal(blockHash, hash);
        assert(requireCanonical);
        assert.equal(address, targetDispatcher);
        assert.deepEqual(storageKeys, [key]);
        return {
          accountProof: ["0x23"],
          storageProof: missing
            ? []
            : [{ key, value: bad ? 1n : BigInt(code) + (cutoff << 8n), proof: ["0x45"] }],
        };
      },
    } as unknown as PublicClient;
    const route: RefundRoute = {
      direction,
      source,
      target,
      sourceDispatcher,
      targetDispatcher,
      sourceOutbox,
      sourceFromBlock: 0n,
      settlement: address(14),
      l1Origin: address(15),
      sourceDomain: v.sourceDomain,
      original,
    };
    const selected = inbound ? { height: 17n, acceptedID } : { originID };
    const plan = await prepareRefund(route, messageID, selected);
    assert.equal(plan.status, "eligible");
    assert.equal(plan.amount, original.asset.amount);
    assert.equal(plan.recipient, original.asset.refundRecipient);
    assert.equal(
      (await prepareRefund({ ...route, original: undefined }, messageID)).status,
      "eligible",
    );
    duplicate = true;
    await assert.rejects(prepareRefund({ ...route, original: undefined }, messageID), /duplicate/);
    const candidate = {
      dispatcher: targetDispatcher,
      targetNumber: 127,
      sourceNonce: 7,
      messageID,
      eventData: encodeAbiParameters(parseAbiParameters("uint8,uint64"), [2, 0n]),
      envelope: v.canonical as Hex,
    };
    assert.equal(
      (await prepareRefund(route, messageID, undefined, async () => candidate)).status,
      "eligible",
    );
    for (const c of [
      { dispatcher: sourceDispatcher },
      { targetNumber: 129 },
      { eventData: "0x" as Hex },
      { sourceNonce: 8 },
      { messageID: zeroHash },
    ])
      await assert.rejects(
        prepareRefund(route, messageID, undefined, async () => ({ ...candidate, ...c })),
      );
    await assert.rejects(
      prepareRefund(route, messageID, inbound ? { originID } : { height: 17n, acceptedID }),
      /direction/,
    );
    if (inbound)
      await assert.rejects(
        prepareRefund(route, messageID, { height: 17n, acceptedID: zeroHash }),
        /Accepted/,
      );
    await assert.rejects(
      prepareRefund({ ...route, sourceDomain: zeroHash }, messageID),
      /original asset/,
    );
    await assert.rejects(prepareRefund(route, zeroHash));
    mismatch = true;
    await assert.rejects(prepareRefund(route, messageID), /authenticated/);
    mismatch = false;
    missing = true;
    await assert.rejects(prepareRefund(route, messageID), /result opening/);
    missing = false;
    bad = true;
    await assert.rejects(prepareRefund(route, messageID), /result opening/);
    bad = false;
    for (code of [0, 1, 4])
      assert.equal((await prepareRefund(route, messageID)).status, "no-cancellation-at-anchor");
    code = 3;
    cutoff = 7n;
    closed = 7n;
    await assert.rejects(prepareRefund(route, messageID), /boundary/);
    cutoff = 8n;
    await assert.rejects(prepareRefund(route, messageID), /boundary/);
    closed = 8n;
    assert.equal((await prepareRefund(route, messageID)).status, "eligible");
    debit = 2;
    assert.equal((await prepareRefund(route, messageID)).status, "paid");
    debit = 0;
    await assert.rejects(prepareRefund(route, messageID), /debit/);
    assert.equal(simulated, 4);
    debit = 1;
    const view = await messageView(
      {
        direction,
        source,
        target,
        sourceDispatcher,
        dispatcher: targetDispatcher,
        outbox: sourceOutbox,
        domain: v.sourceDomain,
        capacity: 7n,
        fromBlock: 0n,
        settlement: route.settlement,
        l1Origin: route.l1Origin,
      },
      original,
    );
    assert.deepEqual(view.availableActions, ["refund"]);
    assert.deepEqual(view.confirmation, { chain: "target", blockHash: hash });
    assert.equal(simulated, 5);
  });
}
