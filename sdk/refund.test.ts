import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import {
  createPublicClient,
  custom,
  decodeAbiParameters,
  encodeAbiParameters,
  getFunctionSelector,
  parseAbiParameters,
  toEventSelector,
  toHex,
  zeroAddress,
  zeroHash,
  type Hash,
  type Hex,
} from "viem";
import { prepareRefund, type RefundRoute } from "./refund.ts";

const vectors: {
  canonical: Hex;
  messageID: Hash;
  sourceDomain: Hash;
  descriptor: { direction: number };
  message: {
    assetId: Hash;
    mappingVersion: number;
    amount: string;
    refundRecipient: Hex;
    sourceNonce: string;
  };
}[] = JSON.parse(
  readFileSync(new URL("../spec/testvectors/bridge/asset.json", import.meta.url), "utf8"),
);
const word = (n: number) => toHex(n, { size: 32 });
const postType = "(uint64,bytes32,bytes32,uint64,bytes32,bytes32,(bool,bytes32,bytes32,uint64))";
const headHash = word(1),
  targetHash = word(2),
  targetRoot = word(3),
  accepted = word(4),
  later = word(5),
  originID = word(6);
const post = [
  40n,
  zeroHash,
  zeroHash,
  29n,
  targetHash,
  targetRoot,
  [false, zeroHash, zeroHash, 0n],
] as const;
const targetOrigin = [29n, 100n, targetHash, targetRoot, word(7), word(8)] as const;
const originType = "(uint64,uint64,bytes32,bytes32,bytes32,bytes32)";
const entitlementType = "(bytes32,bytes32,bytes32,uint32,uint256,address,bytes32,bytes32)";
const sourceAccount = toHex(1, { size: 20 }),
  targetAccount = toHex(2, { size: 20 });
const proofNodes = ["0x1234"];
const messageTopic = toEventSelector("MessageAppended(bytes32,bytes32,uint64,bytes)");
const entitlementTopic = toEventSelector(
  "RefundEntitlementCreated(bytes32," + entitlementType + ")",
);
const rangeTopic = toEventSelector(
  "RangeAccepted(uint64,uint64,bytes32,bytes32," + postType + "," + postType + ",bytes32[])",
);
const rangeData = encodeAbiParameters(
  parseAbiParameters("uint64,uint64," + postType + "," + postType + ",bytes32[]"),
  [38n, 40n, post, post, [word(19)]],
);
const implementationSlot = "0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc";

for (const direction of ["e2m", "m2e"] as const) {
  test(
    direction +
      " refund requires an anchored entitlement, original terms and pinned source simulation",
    async () => {
      const inbound = direction === "e2m";
      const v = vectors.find((v) => v.descriptor.direction === (inbound ? 0 : 1))!;
      const entitlement = [
        v.sourceDomain,
        v.messageID,
        v.message.assetId,
        v.message.mappingVersion,
        BigInt(v.message.amount),
        v.message.refundRecipient,
        word(15),
        word(16),
      ] as const;
      const candidate = {
        messageID: v.messageID,
        dispatcher: targetAccount,
        targetNumber: 29,
        eventData: encodeAbiParameters(parseAbiParameters(entitlementType), [entitlement]),
        envelope: v.canonical,
      };
      let paid = false,
        simulationFails = false,
        simulationCount = 0;
      const source = createPublicClient({
        transport: custom(
          {
            async request({ method, params }) {
              if (method === "eth_getBlockByNumber") return { hash: headHash, number: "0x2a" };
              if (method === "eth_getLogs") {
                if (params[0].address === sourceAccount) {
                  assert.deepEqual(params[0].topics, [messageTopic, v.messageID, null, null]);
                  return [
                    {
                      address: sourceAccount,
                      topics: [
                        messageTopic,
                        v.messageID,
                        v.sourceDomain,
                        toHex(BigInt(v.message.sourceNonce), { size: 32 }),
                      ],
                      data: encodeAbiParameters(parseAbiParameters("bytes"), [v.canonical]),
                    },
                  ];
                }
                assert.equal(params[0].topics[0], rangeTopic);
                return [accepted, later].map((id) => ({
                  address: zeroAddress,
                  topics: [rangeTopic, id, zeroHash],
                  data: rangeData,
                }));
              }
              assert.equal(method, "eth_call");
              assert.deepEqual(params[1], { blockHash: headHash, requireCanonical: true });
              const data: Hex = params[0].data;
              switch (data.slice(0, 10)) {
                case getFunctionSelector("refundPaid(bytes32)"):
                  return word(paid ? 1 : 0);
                case getFunctionSelector("isAcceptedFinalized(bytes32)"):
                  return word(data.endsWith(accepted.slice(2)) ? 1 : 0);
                case getFunctionSelector("readAcceptedRecord(uint64)"):
                  return encodeAbiParameters(
                    parseAbiParameters("(bytes32,bytes32," + postType + "),bytes32"),
                    [[zeroHash, zeroHash, post], accepted],
                  );
                case getFunctionSelector("latest()"):
                  return encodeAbiParameters(parseAbiParameters(originType), [targetOrigin]);
                case getFunctionSelector("identity(" + originType + ")"):
                  return originID;
                case getFunctionSelector("getOrigin(bytes32)"):
                  return encodeAbiParameters(parseAbiParameters(originType), [targetOrigin]);
                default: {
                  const tail = inbound
                    ? "uint64,bytes32,bytes[]"
                    : "bytes32,(bytes[],bytes[],bytes[])";
                  // Decode the source transaction using the Solidity wire layout independently of the builder.
                  const signature =
                    "refund(bytes," + entitlementType + "," + tail + ",(bytes[],bytes[]))";
                  assert.equal(data.slice(0, 10), getFunctionSelector(signature));
                  const args = decodeAbiParameters(
                    parseAbiParameters(signature.slice(7, -1)),
                    ("0x" + data.slice(10)) as Hex,
                  );
                  assert.equal(args[0], v.canonical);
                  assert.equal(args[2], inbound ? 40n : originID);
                  assert.deepEqual(args.at(-1), [proofNodes, proofNodes]);
                  simulationCount++;
                  if (simulationFails) throw Error("invalid source principal");
                  return "0x";
                }
              }
            },
          },
          { retryCount: 0 },
        ),
      });
      const target = createPublicClient({
        transport: custom(
          {
            async request({ method, params }) {
              if (method === "eth_getBlockByHash") {
                assert.equal(params[0], targetHash);
                return { hash: targetHash, number: "0x1d", stateRoot: targetRoot };
              }
              if (method === "eth_getLogs") {
                assert.equal(params[0].address, targetAccount);
                assert.deepEqual(params[0].topics, [entitlementTopic, v.messageID]);
                assert.equal(params[0].toBlock, "0x1d");
                return [
                  {
                    address: targetAccount,
                    topics: [entitlementTopic, v.messageID],
                    data: candidate.eventData,
                  },
                ];
              }
              assert.equal(method, "eth_getProof");
              const [address, keys, ref] = params;
              assert.deepEqual(ref, { blockHash: targetHash, requireCanonical: true });
              if (address === targetAccount) assert.equal(keys.length, inbound ? 2 : 3);
              else assert.deepEqual([address, keys], [toHex(7, { size: 20 }), []]);
              return {
                address,
                balance: "0x0",
                nonce: "0x0",
                codeHash: zeroHash,
                storageHash: zeroHash,
                accountProof: proofNodes,
                storageProof: keys.map((key: Hash) => ({
                  key,
                  proof: proofNodes,
                  value: key === implementationSlot ? "0x7" : "0x1",
                })),
              };
            },
          },
          { retryCount: 0 },
        ),
      });
      const route: RefundRoute = {
        source,
        target,
        direction,
        sourceOutbox: sourceAccount,
        sourceDispatcher: sourceAccount,
        targetDispatcher: targetAccount,
        settlement: zeroAddress,
        finality: zeroAddress,
        l1Origin: zeroAddress,
        sourceFromBlock: 0n,
        targetFromBlock: 0n,
      };
      const build = () => prepareRefund(route, v.messageID, undefined, async () => candidate);
      const result = await build();
      assert.equal(result.status, "eligible");
      if (result.status === "eligible") {
        assert.equal(result.amount, BigInt(v.message.amount));
        assert.equal(result.recipient.toLowerCase(), v.message.refundRecipient.toLowerCase());
        assert.deepEqual([result.transaction.to, result.transaction.value], [sourceAccount, 0n]);
      }
      assert.equal(simulationCount, 1);
      assert.deepEqual(await prepareRefund(route, v.messageID), result);
      const pre = await prepareRefund(route, v.messageID, undefined, async () => ({
        ...candidate,
        targetNumber: 30,
      }));
      assert.equal(pre.status, "no-entitlement-at-anchor");
      await assert.rejects(
        () =>
          prepareRefund(route, v.messageID, undefined, async () => ({
            ...candidate,
            envelope: vectors.find((w) => w.messageID !== v.messageID)!.canonical,
          })),
        /differs from original Envelope/,
      );
      if (inbound)
        await assert.rejects(
          () => prepareRefund(route, v.messageID, { height: 41n, acceptedID: later }),
          /finality missing/,
        );
      simulationFails = true;
      await assert.rejects(build, /invalid source principal/);
      paid = true;
      assert.deepEqual(await build(), { status: "paid", messageID: v.messageID });
    },
  );
}
