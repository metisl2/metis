// Build deployment inputs from the same network directory used by metis-node.
import assert from "node:assert/strict";
import { preservedTokens } from "./legacy.mjs";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { bridgeSourceDomain } from "@metisl2/sdk/bridge";
import { isAddressEqual, zeroAddress, zeroHash } from "viem";
import { parseProtocolJSON } from "../da/protocol-json.mjs";
import { beaconPreset, requireGenesisForks } from "../l1/preset.mjs";

// Every inherited token sharing an underlying claims the same opening, once.
// Unapproved liabilities may also require custody, independently of admission.
export function checkOpening(legacy, m) {
  assert.equal(legacy.approvedMappings, m.Migration.ApprovedMappings, "approved mappings");
  assert.equal(legacy.tokens.length, legacy.amounts.length, "opening length");
  const balances = new Map();
  let previous = zeroAddress;
  for (const [i, raw] of legacy.tokens.entries()) {
    const token = raw.toLowerCase();
    const balance = BigInt(legacy.amounts[i]);
    assert(
      token > previous && !isAddressEqual(token, m.GenericBridge.L1METISToken) && balance > 0n,
      "invalid opening",
    );
    balances.set(token, balance);
    previous = token;
  }
  for (const { Registration: r, Funding: f } of m.Migration.AssetApprovals ?? []) {
    if (
      isAddressEqual(r.L1Token, zeroAddress) ||
      isAddressEqual(r.L1Token, m.GenericBridge.L1METISToken)
    )
      continue;
    assert(
      (balances.get(r.L1Token.toLowerCase()) ?? 0n) >= BigInt(f.AttributableBacking),
      "opening below approved backing",
    );
  }
  return { ...legacy, preservedTokens: preservedTokens(m) };
}

export function genesisConfig(stage, settings, local) {
  requireGenesisForks(settings);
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
  if (stage === "bridge") {
    assert.equal(Boolean(settings.legacy), Boolean(m.Migration), "bridge deployment mode");
    if (m.Migration) settings = { ...settings, legacy: checkOpening(settings.legacy, m) };
  }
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
  common.outboxDomain = b
    ? bridgeSourceDomain({
        sourceChainId: BigInt(m.ChainID),
        sourceNetworkInstanceId: m.Instance,
        targetChainId: BigInt(chainId),
        targetNetworkInstanceId: genesisHash,
        outboxInstanceId: b.L2OutboxInstanceID,
        bridgeVersion: b.L2BridgeVersion,
        direction: 1,
      })
    : zeroHash;
  // Both stages must agree on the four roots installed by the settlement initializer.
  // protocol-schedule and code-hashes each load the approved Genesis and verify commitments.
  const roots = json(join(dir, "commitments.json"));
  common.anchor = [
    roots.GenesisBlockID,
    roots.ConsensusStateRoot,
    roots.ExecutionBlockHash,
    roots.ExecutionStateRoot,
  ];
  const schedule = genesis("protocol-schedule");
  assert.equal(
    candidate.ProtocolVersion,
    schedule.initialProtocolVersion,
    "candidate initial protocol version",
  );
  common.initialProtocolVersion = schedule.initialProtocolVersion;
  common.upgradeTimestamps = schedule.upgrades.map((p) => BigInt(p.timestamp));
  common.upgradeVersions = schedule.upgrades.map((p) => p.version);
  common.historyVersion = 1;
  if (b?.Settlement)
    assert.equal(b.HistoryVersion, common.historyVersion, "Genesis history version");
  if (stage === "settlement") {
    if (b?.Settlement) {
      assert.equal(b.HistoryInstance, settings.historyInstance, "Genesis history instance");
    }
    return {
      ...common,
      slotsPerEpoch: beaconPreset(local && !local.beacon ? undefined : authority.preset)
        .slotsPerEpoch,
      approved: b?.Settlement
        ? {
            Settlement: b.Settlement,
            HistoryRegistry: b.HistoryRegistry,
          }
        : {},
      approvedSettlementInstance: b?.SettlementInstance,
    };
  }
  assert(b, "bridge Genesis descriptor required");
  const addresses = json("spec/protocol/v1.json").SystemAddresses;
  const hashes = local?.hashes ?? genesis("code-hashes");
  const runtime = (address) => {
    const hash = Object.entries(hashes).find(
      ([key]) => key.toLowerCase() === address.toLowerCase(),
    )?.[1];
    assert(hash, "missing Genesis runtime " + address);
    return hash;
  };
  const prior = json(join(settings.settlementDirectory, "addresses.json"));
  // The production proof profile is portable. Compare the approved authority parameters
  // with the original Registry deployment even when the proxy address is unchanged.
  if (!local) {
    const { config } = json(join(settings.settlementDirectory, "plan.json"));
    requireGenesisForks(config);
    assert.equal(
      config.slotsPerEpoch,
      beaconPreset(authority.preset).slotsPerEpoch,
      "Genesis preset",
    );
    if (b.Settlement)
      assert.equal(config.historyInstance, b.HistoryInstance, "Genesis history instance");
  }
  if (b.Settlement) {
    for (const [name, binding] of [
      ["HistoryRegistry", b.HistoryRegistry],
      ["Settlement", b.Settlement],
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
    l1BridgeVersion: b.L1BridgeVersion,
    l2BridgeVersion: b.L2BridgeVersion,
    l1OutboxInstance: b.L1OutboxInstanceID,
    l2OutboxInstance: b.L2OutboxInstanceID,
    epochCapacity: b.EpochCapacity,
    maxTargetGas: b.MaxTargetGas,
    maxDataBytes: b.MaxDataBytes,
    receiverCodeHash: runtime(addresses.L2BridgeDispatcher),
    outboxCodeHash: runtime(addresses.L2Outbox),
    factoryCodeHash: runtime("0x4e59b44847b379578588920cA78FbF26c0B4956C"),
    approved: b.Hub
      ? {
          Hub: b.Hub,
          Dispatcher: b.Receiver,
          Escrow: b.Escrow,
          Registry: b.Registry,
        }
      : {},
    approvedMETIS: b.L1METISToken,
    approvedSettlementInstance: b.SettlementInstance,
  };
}
