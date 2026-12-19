// Capture the two submitted ordinary transactions and their applied origins for offline replay.
import { bridgeRootIdentityID } from "@metisl2/sdk/bridge";
import assert from "node:assert/strict";
import {
  encodeAbiParameters,
  decodeAbiParameters,
  decodeFunctionData,
  encodeFunctionData,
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
  const address = system.L2BridgeDispatcher,
    receiver = abi("L2BridgeDispatcher"),
    originABI = abi("L1Origin");
  const transaction = async (eventName) => {
    const logs = await client.getContractEvents({
      address,
      abi: receiver,
      eventName,
      fromBlock: 0n,
      strict: true,
    });
    if (new Set(logs.map((log) => log.transactionHash)).size !== 1)
      throw Error("expected one transaction for " + eventName);
    return (await client.getTransaction({ hash: logs[0].transactionHash })).input;
  };
  const enable = await transaction("ReceivePrepared"),
    execute = await transaction("MessageExecuted");
  const {
    args: [, start],
  } = decodeFunctionData({ abi: receiver, data: enable });
  const {
    args: [directIdentity, , envelope, aux],
  } = decodeFunctionData({
    abi: receiver,
    data: direct,
  });
  const call = decodeFunctionData({ abi: receiver, data: execute });
  let [identity, proof] = call.args;
  if (call.functionName === "executeMessages") {
    const batch = call.args[0];
    const id = bridgeRootIdentityID(directIdentity);
    const root = batch.roots.find((entry) => bridgeRootIdentityID(entry.identity) === id);
    assert(root, "selected message root missing from executed batch");
    identity = root.identity;
    [proof] = decodeAbiParameters(
      [receiver.find((entry) => entry.name === "execute").inputs[1]],
      root.authenticationEvidence,
    );
  }
  assert.deepEqual(directIdentity, identity);
  const single = encodeFunctionData({
    abi: receiver,
    functionName: "execute",
    args: [identity, proof, envelope, aux],
  });
  const applied = async (id) => {
    const origin = await client.readContract({
      address: system.L1Origin,
      abi: originABI,
      functionName: "getOrigin",
      args: [id],
    });
    if (id === proof.originIdentity)
      assert(
        origin.blockNumber >= BigInt(hubUpgrade.number),
        "first delivery must prove the upgraded Hub",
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
  const binding = (x) => [x.Account, x.CodeHash];
  const deployment = encodeAbiParameters(receiver.find((f) => f.type === "constructor").inputs, [
    b.Owner,
    domain,
    0,
    [binding(b.Settlement), manifest.Instance, b.SettlementInstance],
    binding(bridge.Hub),
    b.EpochCapacity,
  ]);
  return {
    rootVector: { identity, id: bridgeRootIdentityID(identity) },
    chainId: manifest.ChainID,
    owner: b.Owner,
    deployment,
    initial: await applied(start),
    origin: await applied(proof.originIdentity),
    enable,
    execute: single,
  };
}
