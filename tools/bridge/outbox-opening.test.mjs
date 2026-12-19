// Existing chain receipt and Ethereum storage openings used by the Solidity cache test.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { decodeAbiParameters, decodeFunctionData, zeroHash, zeroAddress } from "viem";
import { verifyOutboxOpening } from "@metisl2/sdk/outbox-opening";
const read = (p) => JSON.parse(readFileSync(new URL(p, import.meta.url)));
const fixture = read("../../spec/testvectors/bridge/cache.json");
const abi = (n) => read("../../contracts/out/" + n + ".sol/" + n + ".json").abi;
test("historical Outbox evidence opens only the approved account, code and exact count/root paths", async () => {
  const receiver = abi("L2BridgeDispatcher");
  const {
    args: [root, proof],
  } = decodeFunctionData({ abi: receiver, data: fixture.execute });
  const proxy = decodeAbiParameters(
    receiver.find((f) => f.type === "constructor").inputs,
    fixture.deployment,
  )[4];
  const [{ stateRoot }] = decodeAbiParameters(
    abi("L1Origin").find((f) => f.name === "getOrigin").outputs,
    fixture.origin,
  );
  const args = [
    stateRoot,
    proxy.account,
    proxy.codeHash,
    root,
    proof.account,
    proof.tree.count,
    proof.tree.root,
  ];
  await verifyOutboxOpening(...args);
  for (const [field, value] of [
    [0, zeroHash],
    [1, zeroAddress],
    [2, zeroHash],
    [3, { ...root, bridgeVersion: 2 }],
    [3, { ...root, epochStartNonce: root.epochStartNonce + 1n }],
    [3, { ...root, epochCapacity: root.epochCapacity + 1n }],
    [3, { ...root, root: zeroHash }],
    [4, [...args[4], args[4][0]]],
    [5, args[6]],
    [6, args[5]],
  ]) {
    await assert.rejects(() => verifyOutboxOpening(...args.with(field, value)));
  }
});
