// Build deployment inputs from the same fresh network directory used by metis-node.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { bridgeSourceDomain } from "@metisl2/sdk/bridge";
import { zeroHash } from "viem";
import { parseProtocolJSON } from "../da/protocol-json.mjs";
import { beaconPreset } from "../l1/preset.mjs";

export function genesisConfig(stage, settings, local) {
  const dir = settings.genesisDirectory;
  const json = (file) => parseProtocolJSON(readFileSync(file));
  const genesis = (command) =>
    parseProtocolJSON(
      execFileSync(
        "go",
        [
          "run",
          "./cmd/metis-node",
          "genesis",
          ...(command === "build" ? [command] : ["inspect", command]),
          "--network",
          dir,
        ],
        {
          maxBuffer: 16 * 1024 * 1024,
        },
      ),
    );
  const m = local?.manifest ?? json(join(dir, "manifest.json"));
  const authority = json(join(dir, "authority.json"));
  // On a planning fork the candidate bridge descriptors precede their final L1 bindings.
  const candidate = settings.candidateManifest ? json(settings.candidateManifest) : m;
  assert.equal(candidate.Instance, m.Instance, "candidate network instance");
  assert.equal(candidate.ChainID, m.ChainID, "candidate L2 chain ID");
  const b = candidate.GenericBridge;
  assert(!m.Migration, "fresh Genesis required");
  const chainId = local?.chainId ?? authority.chain.chainId;
  const genesisHash = local?.genesisHash ?? authority.genesis;
  const common = {
    ...settings,
    development: Boolean(local),
    chainId,
    genesisHash,
    network: m.Instance,
  };
  if (b) assert.equal(b.L1ChainID, chainId, "bridge L1 chain");
  const domain = (instance) =>
    bridgeSourceDomain({
      sourceChainId: BigInt(m.ChainID),
      sourceNetworkInstanceId: m.Instance,
      targetChainId: BigInt(chainId),
      targetNetworkInstanceId: genesisHash,
      outboxInstanceId: instance,
      messageVersion: 1,
      commitmentVersion: 1,
      direction: 1,
    });
  common.outboxDomain = b ? domain(b.L2OutboxInstance) : zeroHash;
  common.successorOutboxDomain = b?.L2Transition?.ActivationBlock
    ? domain(b.L2Transition.SuccessorInstance)
    : zeroHash;
  // Both stages must agree on the four roots installed by the settlement initializer.
  // source-profiles and code-hashes each load the approved Genesis and verify commitments.
  const roots = json(join(dir, "commitments.json"));
  common.anchor = [
    roots.GenesisBlockID,
    roots.ConsensusStateRoot,
    roots.ExecutionBlockHash,
    roots.ExecutionStateRoot,
  ];
  common.outboxActivationE = b?.L2Transition?.ActivationBlock ?? 0;
  const schedule = genesis("source-profiles");
  common.profileStarts = schedule.map((p) => p.start);
  common.profiles = schedule.map((p) => p.profile);
  if (stage === "settlement") {
    if (b?.Settlement) {
      assert.equal(b.HistoryInstance, settings.historyInstance, "Genesis history instance");
      assert.equal(b.HistoryProfile, settings.historyProfile, "Genesis history profile");
    }
    return {
      ...common,
      slotsPerEpoch: beaconPreset(local && !local.beacon ? undefined : authority.preset)
        .slotsPerEpoch,
      gloasEpoch: local && !local.beacon ? 2n ** 64n - 1n : authority.gloasEpoch,
      approved: b?.Settlement
        ? {
            Settlement: b.Settlement.Proxy,
            SettlementImplementation: b.Settlement.Implementation,
            HistoryRegistry: b.HistoryRegistry.Proxy,
            HistoryRegistryImplementation: b.HistoryRegistry.Implementation,
          }
        : {},
      approvedSettlementInstance: b?.SettlementInstance,
      approvedSettlementProfile: b?.SettlementProfile,
    };
  }
  assert(b, "bridge Genesis descriptor required");
  const addresses = json("genesis/profile.json").SystemAddresses;
  const hashes = local?.hashes ?? genesis("code-hashes");
  const runtime = (address) => {
    const hash = Object.entries(hashes).find(
      ([key]) => key.toLowerCase() === address.toLowerCase(),
    )?.[1];
    assert(hash, "missing Genesis runtime " + address);
    return hash;
  };
  const prior = json(join(settings.settlementDirectory, "addresses.json"));
  if (b.Settlement) {
    for (const [name, binding] of [
      ["HistoryRegistry", b.HistoryRegistry.Proxy],
      ["HistoryRegistryImplementation", b.HistoryRegistry.Implementation],
      ["Settlement", b.Settlement.Proxy],
      ["SettlementImplementation", b.Settlement.Implementation],
    ]) {
      assert.equal(prior.contracts[name].address.toLowerCase(), binding.Account.toLowerCase());
      assert.equal(prior.contracts[name].codeHash, binding.CodeHash);
    }
  }
  return {
    ...common,
    settlement: prior.contracts.Settlement.address,
    l2ChainId: m.ChainID,
    genesisHeight: m.ExecutionGenesisHeight ?? 0,
    l1OutboxInstance: b.L1OutboxInstance,
    l2OutboxInstance: b.L2OutboxInstance,
    epochCapacity: b.EpochCapacity,
    maxTargetGas: b.MaxTargetGas,
    maxDataBytes: b.MaxDataBytes,
    l1Transition: b.L1Transition,
    l2Transition: b.L2Transition,
    receiverCodeHash: runtime(addresses.L2BridgeDispatcher),
    outboxCodeHash: runtime(addresses.L2Outbox),
    factoryCodeHash: runtime("0x4e59b44847b379578588920cA78FbF26c0B4956C"),
    approved: b.Hub
      ? {
          Hub: b.Hub.Proxy,
          HubImplementation: b.Hub.Implementation,
          Dispatcher: b.Receiver.Proxy,
          DispatcherImplementation: b.Receiver.Implementation,
        }
      : {},
    approvedMETIS: b.L1METISToken,
    approvedSettlementInstance: b.SettlementInstance,
    approvedSettlementProfile: b.SettlementProfile,
  };
}
