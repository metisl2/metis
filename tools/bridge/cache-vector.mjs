// Recover the exact first root proof and the bootstrapping transaction from a fresh chain.
import { bridgeRootIdentityID } from "@metisl2/sdk/bridge";
import assert from "node:assert/strict";
import {
  encodeAbiParameters,
  decodeAbiParameters,
  decodeFunctionData,
  encodeFunctionData,
  keccak256,
  parseAbiParameters,
} from "viem";

export async function cacheVector(
  client,
  system,
  manifest,
  bridge,
  route,
  abi,
  direct,
  hubUpgrade,
) {
  const receiver = abi("L2BridgeDispatcher"),
    originABI = abi("L1Origin");
  const logs = (address, abi, eventName) =>
    client.getContractEvents({ address, abi, eventName, fromBlock: 0n, strict: true });
  const {
    args: [[one]],
  } = decodeFunctionData({ abi: receiver, data: direct });
  assert.equal(one.rootProof, "0x");
  const roots = await logs(system.L2BridgeDispatcher, receiver, "RootAuthenticated");
  const matching = roots.filter((e) => e.args.rootCount === one.rootCount);
  assert.equal(matching.length, 1);
  const [
    {
      args: { root, proofHash },
      transactionHash,
    },
  ] = matching;
  const execute = (await client.getTransaction({ hash: transactionHash })).input;
  const {
    functionName,
    args: [ranges],
  } = decodeFunctionData({ abi: receiver, data: execute });
  assert.equal(functionName, "executeMessages");
  const part = ranges.find(
    (r) => r.rootCount === one.rootCount && keccak256(r.rootProof) === proofHash,
  );
  assert(part, "proof bytes missing from original transaction");
  const [originID] = decodeAbiParameters(parseAbiParameters("bytes32"), part.rootProof);
  const bootstrap = await logs(system.L2Outbox, abi("L2Outbox"), "BootstrapVerified");
  assert.equal(bootstrap.length, 1);
  const enable = (await client.getTransaction({ hash: bootstrap[0].transactionHash })).input;
  const single = encodeFunctionData({
    abi: receiver,
    functionName: "executeMessages",
    args: [[{ ...one, rootProof: part.rootProof }], 0n, false],
  });
  await client.call({ to: system.L2BridgeDispatcher, data: single });
  const applied = async (id) => {
    const origin = await client.readContract({
      address: system.L1Origin,
      abi: originABI,
      functionName: "getOrigin",
      args: [id],
    });
    if (id === originID)
      assert(
        origin.blockNumber >= BigInt(hubUpgrade.number),
        "delivery must prove the upgraded Hub",
      );
    return encodeAbiParameters(originABI.find((f) => f.name === "getOrigin").outputs, [origin]);
  };
  const b = manifest.GenericBridge;
  const domain = [
    b.L1ChainID,
    route.genesisHash,
    manifest.ChainID,
    manifest.Instance,
    b.L1OutboxInstanceID,
    b.L1BridgeVersion,
    0,
  ];
  const deployment = encodeAbiParameters(receiver.find((f) => f.type === "constructor").inputs, [
    b.DispatcherOwner,
    domain,
    [bridge.Hub.Account, bridge.Hub.CodeHash],
    b.EpochCapacity,
    bridge.l1Escrow,
  ]);
  const epochCapacity = BigInt(b.EpochCapacity),
    epoch = one.startNonce / epochCapacity,
    epochStartNonce = epoch * epochCapacity;
  const identity = {
    sourceDomain: bridge.outboxInstances.e2m.domain,
    bridgeVersion: b.L1BridgeVersion,
    epochCapacity,
    epoch,
    epochStartNonce,
    epochCount: one.rootCount - epochStartNonce,
    rootGlobalCount: one.rootCount,
    root,
  };
  return {
    rootVector: { identity, id: bridgeRootIdentityID(identity), proofHash },
    chainId: manifest.ChainID,
    owner: b.DispatcherOwner,
    deployment,
    initial: await applied(bootstrap[0].args.originID),
    origin: await applied(originID),
    enable,
    execute: single,
    transactionHash,
  };
}
