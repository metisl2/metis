import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  createPublicClient,
  custom,
  fromRlp,
  toFunctionSelector,
  toHex,
  zeroAddress,
  zeroHash,
  type Hex,
} from "viem";
import { estimateWalletTransaction, deliveryState, parseWalletMessage } from "@metisl2/sdk/wallet";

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
  const blockHash = toHex(42, { size: 32 });
  let cutoff = asset.sourceNonce + 1n;
  let status = 0;
  const target = createPublicClient({
    transport: custom({
      request: async ({ method, params }) => {
        if (method === "eth_getBlockByNumber") return { hash: blockHash, transactions: [] };
        assert.equal(method, "eth_call");
        assert.deepEqual(params[1], { blockHash, requireCanonical: true });
        const selector = params[0].data.slice(0, 10);
        if (selector === toFunctionSelector("messageStatus(bytes32)"))
          return toHex(status, { size: 32 });
        if (selector === toFunctionSelector("retirementCutoff(bytes32,uint32)"))
          return toHex(cutoff, { size: 32 });
        assert.equal(selector, toFunctionSelector("deliveryPaused()"));
        return toHex(1, { size: 32 });
      },
    }),
  });
  const route = { target, to: net };
  assert.equal((await deliveryState(route, generic)).waiting, "paused");
  assert.equal((await deliveryState(route, asset)).retirement, true);
  status = 3;
  assert.equal((await deliveryState(route, generic)).waiting, "disabled");
  assert.deepEqual(await deliveryState(route, asset), { blockHash, status, retirement: true });
  cutoff = asset.sourceNonce;
  assert.equal((await deliveryState(route, asset)).waiting, "disabled");
  status = 0;
  assert.equal((await deliveryState(route, asset)).waiting, "paused");
  status = 2;
  assert.deepEqual(await deliveryState(route, asset), { blockHash, status });
  status = 4;
  await assert.rejects(deliveryState(route, generic), /Unsupported bridge message status/);
});
test("a missing delegated target waits without offering a paid execution", async () => {
  assert.equal(generic.kind, "generic");
  let delegateCode = "0x";
  const client = createPublicClient({
    transport: custom({
      request: async ({ method, params }) => {
        if (method === "eth_getBlockByNumber") return { hash: zeroHash, transactions: [] };
        assert.deepEqual(params[1], { blockHash: zeroHash, requireCanonical: true });
        if (method === "eth_call") return zeroHash;
        assert.equal(method, "eth_getCode");
        return params[0].toLowerCase() === generic.generic.target.toLowerCase()
          ? "0xef0100" + zeroAddress.slice(2)
          : delegateCode;
      },
    }),
  });
  const route = { target: client, to: net };
  assert.equal((await deliveryState(route, generic)).waiting, "target");
  delegateCode = "0x00";
  assert.equal((await deliveryState(route, generic)).waiting, undefined);
});
test("Metis fee request includes all twelve dynamic transaction fields and separates DA from execution", async () => {
  const estimate = {
    parentBlockId: "0x" + "12".repeat(32),
    height: "0x64",
    executionTime: "0x3e8",
    estimatedOpenTime: "0x3e7",
    productionSource: "validator",
    coinbase: "0x" + "21".repeat(20),
    protocolVersion: "0x1",
    gas: "0x5300",
    executionFeeBudget: "0xa600",
    daFee: "0x100",
  };
  const client = createPublicClient({
    transport: custom({
      request: async ({ method, params }) => {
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
        assert.equal(fields[4], "0x", "leave gas uncapped until the producer is known");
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
    estimatedOpenTime: 999n,
    productionSource: "validator",
    coinbase: estimate.coinbase,
    protocolVersion: 1n,
  });
  // At the same parent the jailed member can become eligible before signing.
  estimate.estimatedOpenTime = "0x3e8";
  estimate.productionSource = "auction";
  estimate.coinbase = "0x" + "31".repeat(20);
  estimate.gas = "0x5500";
  estimate.executionFeeBudget = "0xaa00";
  const auction = await prepare();
  assert.deepEqual(auction.metis, {
    ...quote.metis,
    estimatedOpenTime: 1000n,
    productionSource: "auction",
    coinbase: estimate.coinbase,
  });
  assert.equal(auction.gas, 0x5500n);
  assert.equal(auction.execution, 0xaa00n);
  assert.equal(auction.da, quote.da);
  estimate.executionFeeBudget = "0x1";
  await assert.rejects(prepare, /execution fee budget/);
  estimate.executionFeeBudget = "0xaa00";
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
