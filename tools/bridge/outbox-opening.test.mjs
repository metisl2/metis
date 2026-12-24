// Shared Ethereum trie paths, including the compressed root opening.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import {
  decodeAbiParameters,
  decodeFunctionData,
  encodeAbiParameters,
  keccak256,
  parseAbiParameters,
  zeroHash,
  zeroAddress,
} from "viem";
import {
  bridgeMessageID,
  bridgeRootIdentityID,
  bridgeSourceDomain,
  envelopeType,
  messageStatusSlot,
} from "@metisl2/sdk/bridge";
import { verifyProof } from "@metisl2/sdk/imt";
import { verifyOutboxOpening } from "@metisl2/sdk/outbox-opening";
const read = (p) => JSON.parse(readFileSync(new URL(p, import.meta.url)));
const fixture = read("../../spec/testvectors/bridge/openings.json");
test("historical Outbox evidence opens only the approved account, code and exact count/root paths", async () => {
  const root = {
    sourceDomain: fixture.source,
    root: fixture.root,
    epochCapacity: 3n,
    epoch: 0n,
    epochStartNonce: 0n,
    epochCount: 3n,
    rootGlobalCount: 3n,
    bridgeVersion: 1,
  };
  const { who, code, account, compressed } = fixture.hub;
  const args = [fixture.stateRoot, who, code, root, account, compressed[0], compressed[1]];

  await assertOpening(args, fixture.hub.paths[1]);
});
async function assertOpening(args, fullPath) {
  const root = args[3];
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
    [6, fullPath],
  ]) {
    await assert.rejects(() => verifyOutboxOpening(...args.with(field, value)));
  }
}

test("the signed delivery reopens a historical sealed root with its logged digest", async () => {
  const cache = read("../../spec/testvectors/bridge/cache.json");
  const abi = (n) => read("../../contracts/out/" + n + ".sol/" + n + ".json").abi;
  const receiver = abi("L2BridgeDispatcher");
  const [, source, hub, capacity] = decodeAbiParameters(
    receiver.find((f) => f.type === "constructor").inputs,
    cache.deployment,
  );
  const {
    functionName,
    args: [[range]],
  } = decodeFunctionData({ abi: receiver, data: cache.execute });
  assert.equal(functionName, "executeMessages");
  assert.equal(range.messages.length, 1);
  const message = range.messages[0];
  const {
    rootVector: { identity, id, proofHash },
  } = cache;
  for (const k of ["epoch", "epochCapacity", "epochStartNonce", "epochCount", "rootGlobalCount"])
    identity[k] = BigInt(identity[k]);
  assert.equal(bridgeRootIdentityID(identity), id);
  assert.equal(identity.sourceDomain, bridgeSourceDomain(source));
  assert.equal(identity.epochCapacity, capacity);
  assert.equal(identity.rootGlobalCount, range.rootCount);
  assert.equal(keccak256(range.rootProof), proofHash);
  const raw = encodeAbiParameters(envelopeType, [
    message.sourceSender,
    message.messageType,
    message.payload,
  ]);
  const mid = bridgeMessageID(identity.sourceDomain, range.startNonce, raw);
  assert.equal(mid, cache.messageID);
  assert.equal(messageStatusSlot(mid), cache.slot);
  assert(
    verifyProof(
      identity.root,
      mid,
      identity.epochCount,
      range.startNonce - identity.epochStartNonce,
      range.auxiliaryHashes,
    ),
  );
  const [{ stateRoot }] = decodeAbiParameters(
    abi("L1Origin").find((f) => f.name === "getOrigin").outputs,
    cache.origin,
  );
  const [, account, header, tail] = decodeAbiParameters(
    parseAbiParameters("bytes32,bytes[],bytes[],bytes[]"),
    range.rootProof,
  );
  await assertOpening(
    [stateRoot, hub.account, hub.codeHash, identity, account, header, tail],
    [header[0], ...tail],
  );
});
