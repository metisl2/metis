import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  createPublicClient,
  custom,
  fromRlp,
  concatHex,
  toFunctionSelector,
  toHex,
  zeroAddress,
  zeroHash,
  type Hex,
} from "viem";
import { estimateWalletTransaction, deliveryState, parseWalletMessage } from "@metisl2/sdk/wallet";

import { description } from "../src/shared.ts";

function parse(name: string) {
  const v = JSON.parse(
    readFileSync(
      new URL("../../spec/testvectors/bridge/" + name + ".json", import.meta.url),
      "utf8",
    ),
  )[0];
  return parseWalletMessage(v.canonical, { direction: "e2m", domain: v.sourceDomain, nonce: 7n });
}
const asset = parse("asset"),
  generic = parse("generic");
const net = { dispatcher: zeroAddress, chainId: 1 };
const word = (v: number | bigint) => toHex(v, { size: 32 });
test("paused and disabled asset cancellation remains available below the exclusive retirement cutoff", async () => {
  const blockHash = word(42);
  let cutoff = asset.sourceNonce + 1n,
    status = 0;
  const target = createPublicClient({
    transport: custom({
      request: async ({ method, params }) => {
        if (method === "eth_getBlockByNumber") return { hash: blockHash, transactions: [] };
        assert.equal(method, "eth_call");
        assert.deepEqual(params[1], { blockHash, requireCanonical: true });
        const selector = params[0].data.slice(0, 10);
        if (selector === toFunctionSelector("result(bytes32)"))
          return concatHex([word(status), zeroHash]);
        if (selector === toFunctionSelector("receiveRoute(bytes32,bytes32)"))
          return concatHex([word(cutoff ? 2 : 1), word(cutoff)]);
        assert.equal(selector, toFunctionSelector("paused()"));
        return word(1);
      },
    }),
  });
  const r = { target, to: net };
  assert.equal((await deliveryState(r, generic)).waiting, "paused");
  assert.equal((await deliveryState(r, asset)).retirement, true);
  status = 4;
  assert.equal((await deliveryState(r, generic)).waiting, "disabled");
  assert.deepEqual(await deliveryState(r, asset), { blockHash, status, cutoff, retirement: true });
  cutoff = asset.sourceNonce;
  await assert.rejects(deliveryState(r, asset), /boundary/);
  cutoff = 0n;
  assert.equal((await deliveryState(r, asset)).waiting, "disabled");
  status = 0;
  assert.equal((await deliveryState(r, asset)).waiting, "paused");
  status = 2;
  assert.deepEqual(await deliveryState(r, asset), { blockHash, status, cutoff });
  status = 5;
  await assert.rejects(deliveryState(r, generic), /unsupported/);
});
test("target eligibility is resolved by the Dispatcher at the selected block", async () => {
  let callable = false;
  const target = createPublicClient({
    transport: custom({
      request: async ({ method, params }) => {
        if (method === "eth_getBlockByNumber") return { hash: zeroHash, transactions: [] };
        assert.equal(method, "eth_call");
        assert.deepEqual(params[1], { blockHash: zeroHash, requireCanonical: true });
        const sig = params[0].data.slice(0, 10);
        if (sig === toFunctionSelector("result(bytes32)")) return concatHex([zeroHash, zeroHash]);
        if (sig === toFunctionSelector("paused()")) return zeroHash;
        assert.equal(sig, toFunctionSelector("isExecutableTarget(address)"));
        return word(callable ? 1 : 0);
      },
    }),
  });
  const r = { target, to: net };
  assert.equal((await deliveryState(r, generic)).waiting, "target");
  callable = true;
  assert.equal((await deliveryState(r, generic)).waiting, undefined);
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
  let data: Hex = toFunctionSelector("CallFailed()");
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
  data = toFunctionSelector("InvalidDelivery()");
  await assert.rejects(estimate, (err) =>
    description(err, english).includes("waiting or already terminal"),
  );
});
