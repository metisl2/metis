import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  createPublicClient,
  custom,
  encodeAbiParameters,
  encodeEventTopics,
  fromRlp,
  toFunctionSelector,
  parseAbiItem,
  parseAbiParameters,
  toHex,
  zeroAddress,
  zeroHash,
  type Hex,
} from "viem";
import {
  estimateWalletTransaction,
  waitingForDelivery,
  parseWalletMessage,
} from "@metisl2/sdk/wallet";

import { description } from "../src/shared.ts";

const asset = parseWalletMessage(
  JSON.parse(
    readFileSync(new URL("../../spec/testvectors/bridge/asset.json", import.meta.url), "utf8"),
  )[0].canonical,
);
const generic = parseWalletMessage(
  JSON.parse(
    readFileSync(new URL("../../spec/testvectors/bridge/generic.json", import.meta.url), "utf8"),
  )[0].canonical,
);
const net = { dispatcher: zeroAddress, fromBlock: 0, chainId: 1 };
test("paused delivery still permits the retired asset entitlement below its exclusive nonce cutoff", async () => {
  assert.equal(asset.kind, "asset");
  const boundaryType =
    "(bytes32 sourceDomain,bytes32 outboxInstanceId,bytes32 assetId,uint32 mappingVersion,bytes32 mappingCommitment,uint8 direction,uint64 closeSourceNonce)";
  const event = parseAbiItem(
    "event AssetReceivingRetired(bytes32 indexed id," + boundaryType + " boundary)",
  );
  let cutoff = asset.sourceNonce + 1n;
  const client = createPublicClient({
    transport: custom({
      request: async ({ method }) => {
        switch (method) {
          case "eth_call":
            return toHex(1, { size: 32 });
          case "eth_blockNumber":
            return "0x9";
          case "eth_getLogs":
            return [
              {
                address: zeroAddress,
                blockNumber: "0x9",
                blockHash: zeroHash,
                transactionHash: zeroHash,
                logIndex: "0x0",
                transactionIndex: "0x0",
                removed: false,
                topics: encodeEventTopics({ abi: [event], args: { id: zeroHash } }),
                data: encodeAbiParameters(parseAbiParameters(boundaryType), [
                  {
                    sourceDomain: asset.sourceDomain,
                    outboxInstanceId: zeroHash,
                    assetId: asset.asset.assetId,
                    mappingVersion: asset.asset.mappingVersion,
                    mappingCommitment: zeroHash,
                    direction: asset.asset.direction,
                    closeSourceNonce: cutoff,
                  },
                ]),
              },
            ];
          default:
            throw Error(method);
        }
      },
    }),
  });
  const route = { target: client, to: net };
  assert.equal(await waitingForDelivery(route, generic), "paused");
  assert.equal(await waitingForDelivery(route, asset), undefined);
  cutoff = asset.sourceNonce;
  assert.equal(await waitingForDelivery(route, asset), "paused");
});
test("a missing delegated target waits without offering a paid execution", async () => {
  assert.equal(generic.kind, "generic");
  let delegateCode = "0x";
  const client = createPublicClient({
    transport: custom({
      request: async ({ method, params }) => {
        if (method === "eth_call") return zeroHash;
        assert.equal(method, "eth_getCode");
        return params[0].toLowerCase() === generic.generic.target.toLowerCase()
          ? "0xef0100" + zeroAddress.slice(2)
          : delegateCode;
      },
    }),
  });
  const route = { target: client, to: net };
  assert.equal(await waitingForDelivery(route, generic), "target");
  delegateCode = "0x00";
  assert.equal(await waitingForDelivery(route, generic), undefined);
});
test("Metis fee request includes all twelve dynamic transaction fields and separates DA from execution", async () => {
  const estimate = {
    parentBlockId: "0x" + "12".repeat(32),
    height: "0x64",
    executionTime: "0x3e8",
    protocolVersion: "0x1",
    gas: "0x5300",
    executionFeeBudget: "0xa600",
    daFee: "0x100",
  };
  const client = createPublicClient({
    transport: custom({
      request: async ({ method, params }) => {
        if (method === "eth_call") return "0x";
        if (method === "eth_estimateGas") return "0x5208";
        if (method === "eth_getTransactionCount") return "0x2";
        if (method === "eth_getBlockByNumber") return { baseFeePerGas: "0x1", transactions: [] };
        if (method === "eth_maxPriorityFeePerGas") return "0x1";
        assert.equal(method, "metis_estimateTransactionFees");
        assert.equal(params[0], zeroAddress);
        const raw = params[1] as Hex;
        assert.equal(raw.slice(0, 4), "0x02");
        const fields = fromRlp(("0x" + raw.slice(4)) as Hex);
        assert.ok(Array.isArray(fields));
        assert.equal(fields.length, 12);
        assert.deepEqual(fields.slice(9), ["0x", "0x", "0x"]);
        return estimate;
      },
    }),
  });
  const prepare = () =>
    estimateWalletTransaction(client, net.chainId, true, zeroAddress, {
      to: zeroAddress,
      data: "0x",
      value: 0n,
    });
  const quote = await prepare();
  assert.equal(quote.gas, 0x5300n);
  assert.equal(quote.execution, 0xa600n);
  assert.equal(quote.da, 256n);
  assert.deepEqual(quote.metis, {
    parentBlockId: estimate.parentBlockId,
    height: 100n,
    executionTime: 1000n,
    protocolVersion: 1n,
  });
  estimate.executionFeeBudget = "0x1";
  await assert.rejects(prepare, /execution fee budget/);
  estimate.executionFeeBudget = "0xa600";
  estimate.protocolVersion = "0x2";
  await assert.rejects(prepare, /unsupported Metis fee estimate/);
});

test("wallet distinguishes target failure and skipped delivery", async () => {
  let data: Hex = toFunctionSelector("GenericTargetFailed()");
  let estimateSucceeds = false;
  const client = createPublicClient({
    transport: custom(
      {
        async request({ method }) {
          if (method === "eth_getBlockByNumber") return { baseFeePerGas: "0x1" };
          if (method === "eth_maxPriorityFeePerGas") return "0x1";
          if (method === "eth_estimateGas" && estimateSucceeds) return "0x45678";
          throw Object.assign(Error("execution reverted"), { code: 3, data });
        },
      },
      { retryCount: 0 },
    ),
  });
  const english = (text: string) => text;
  const estimate = () =>
    estimateWalletTransaction(client, 1, false, zeroAddress, {
      to: net.dispatcher,
      data: "0x1234",
      value: 0n,
    });
  await assert.rejects(estimate, (err) =>
    description(err, english).includes("target call would fail"),
  );
  // Delivery can become unavailable between estimation and the exact transaction simulation.
  estimateSucceeds = true;
  data = toFunctionSelector("GenericNotDelivered()");
  await assert.rejects(estimate, (err) =>
    description(err, english).includes("waiting or already terminal"),
  );
});
