// Driven by check.sh with a disposable, unlocked Anvil.
import { deriveLegacyLeaves, legacyBatch, checkBatch } from "./legacy.mjs";
import { checkOpening } from "./genesis.mjs";
import { generatePrivateKey, privateKeyToAccount } from "viem/accounts";
import * as accounts from "../bridge/accounts.mjs";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { createServer } from "node:http";
import assert from "node:assert/strict";
import { existsSync, readFileSync, renameSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  concatHex,
  decodeEventLog,
  decodeFunctionData,
  erc20Abi,
  encodeDeployData,
  encodeFunctionData,
  getContractAddress,
  parseAbi,
  zeroAddress,
  http,
  keccak256,
  stringToHex,
  zeroHash,
} from "viem";
import { bridgeSourceDomain } from "@metisl2/sdk/bridge";
import { stringifyProtocolJSON } from "../da/protocol-json.mjs";
import { deployLocal, deriveSettlement, settlementConfig, run, upgradeAction } from "./l1.mjs";
const vector = JSON.parse(readFileSync("spec/testvectors/da/settlement-config.json"));
for (const { protocolVersion, scheduleCommitment, proofConfigHash } of [
  ...vector.prefixes,
  vector.candidate,
]) {
  const c =
    protocolVersion === 2 && scheduleCommitment === vector.candidate.scheduleCommitment
      ? { ...vector, upgradeTimestamps: [vector.candidate.timestamp, vector.upgradeTimestamps[1]] }
      : vector;
  assert.deepEqual(settlementConfig(c, protocolVersion), {
    settlementProgramCommitment: vector.settlementProgramCommitment,
    scheduleCommitment,
    proofConfigHash,
  });
}
const [work, url] = process.argv.slice(2);
const sources = { el0: url, el1: url };
const client = createPublicClient({ transport: http(url) });
const [deployer, upgradeOwner, owner] = await client.request({ method: "eth_accounts" });
const chainId = await client.getChainId();
const genesisHash = (await client.getBlock({ blockNumber: 0n })).hash;
const id = (name) => keccak256(stringToHex(name));
const network = id("network"),
  l2ChainId = 1088,
  l1OutboxInstance = id("e2m"),
  l2OutboxInstance = id("m2e");
const outboxDomain = bridgeSourceDomain({
  sourceChainId: BigInt(l2ChainId),
  sourceNetworkInstanceId: network,
  targetChainId: BigInt(chainId),
  targetNetworkInstanceId: genesisHash,
  outboxInstanceId: l2OutboxInstance,
  bridgeVersion: 1,
  direction: 1,
});
const config = {
  chainId,
  genesisHash,
  network,

  nonce: 0,
  development: true,
  deployer,
  owner: deployer,
  upgradeOwner,
  historyInstance: id("history"),
  historyVersion: 1,
  slotsPerEpoch: 8,
  outboxDomain,
  anchor: ["block", "state", "execution", "storage"].map(id),
  initialProtocolVersion: 1,
  upgradeTimestamps: [],
  upgradeVersions: [],
  publishers: [deployer],
  provers: [owner],
};
const plan = (dir, config, stage = "settlement") =>
  run("plan", join(work, dir), { config, stage, url });
const broadcast = (dir) => run("broadcast", join(work, dir), { url, signing: ["--unlocked"] });
const record = (dir) => join(work, dir, "addresses.json");
await assert.rejects(
  plan("wrong-network", { ...config, genesisHash: zeroHash }),
  /wrong L1 genesis/,
);
await assert.rejects(plan("wrong-chain", { ...config, chainId: chainId + 1 }), /wrong L1 chain ID/);
await plan("stale", config);
// A changed initializer grant leaves the same deployed runtime at every predicted address.
await plan("changed-initializer", config);
const changedFile = join(work, "changed-initializer/plan.json");
const changed = JSON.parse(readFileSync(changedFile));
changed.config.publishers = [upgradeOwner];
writeFileSync(changedFile, JSON.stringify(changed));
await assert.rejects(broadcast("changed-initializer"), /planned transaction inputs changed/);
assert.equal(await client.getTransactionCount({ address: deployer }), 0);
await plan("development", config);
assert(!existsSync(record("development")));
const fixture = await broadcast("development");
await assert.rejects(broadcast("stale"), /stale deployer nonce/);
const nonce = () => client.getTransactionCount({ address: deployer, blockTag: "pending" });
const announced = (await client.getBlock()).timestamp + 3600n;
const external = {
  ...config,
  nonce: await nonce(),
  development: false,
  upgradeTimestamps: [announced],
  upgradeVersions: [2],
  owner,
  settlementProgram: {
    aggregationProgramID: id("aggregate program"),
    childProgramsCommitment: id("approved child program selection"),
    verificationKeyCommitment: id("aggregate verification key"),
    backendJournalSchema: id("journal schema"),
  },
};
const history = getContractAddress({ from: deployer, nonce: BigInt(external.nonce) + 1n });
const { predictedHistoryRegistry, ...expected } = deriveSettlement(external);
assert.equal(predictedHistoryRegistry, history);
// The adapter is portable across deployments. Their actual identities are checked at
// export and before an upgrade, independently of this profile calculation.
const otherDeployment = deriveSettlement({
  ...external,
  nonce: external.nonce + 1,
  genesisHash: id("other execution genesis"),
  network: id("other Metis network"),
  historyInstance: id("other history instance"),
  slotsPerEpoch: 32,
});
assert.notEqual(otherDeployment.predictedHistoryRegistry, history);
assert.equal(otherDeployment.proofConfigHash, expected.proofConfigHash);
const adapter = JSON.parse(
  readFileSync("contracts/out/SettlementVerifierFixture.sol/SettlementVerifierFixture.json"),
);
async function send(transaction) {
  const hash = await client.request({ method: "eth_sendTransaction", params: [transaction] });
  const receipt = await client.waitForTransactionReceipt({ hash });
  assert.equal(receipt.transactionHash, hash);
  assert.equal(receipt.status, "success");
  return receipt;
}
const deployContract = async (artifact, args) => {
  const data = encodeDeployData({ abi: artifact.abi, bytecode: artifact.bytecode.object, args });
  const { contractAddress: address } = await send({ from: owner, data });
  return { address, codeHash: keccak256(await client.getCode({ address })) };
};
const deployAdapter = (configHash) => deployContract(adapter, [configHash]);
external.rangeVerifier = await deployAdapter(expected.proofConfigHash);
await assert.rejects(
  plan("missing-proof-approval", external),
  /independent proof configuration approval/,
);
external.proofConfigHash = expected.proofConfigHash;
external.scheduleCommitment = expected.scheduleCommitment;
await assert.rejects(
  plan("missing-guest-approval", external),
  /independent Guest history approval/,
);
external.guestHistory = {
  genesisHash,
  historyVersion: 1,
  slotsPerEpoch: 8,
  settlementProgramCommitment: expected.settlementProgramCommitment,
};
for (const [field, wrong, reason] of [
  ["genesisHash", id("other Ethereum genesis"), /Guest Ethereum genesis/],
  ["historyVersion", 2, /Guest history version/],
  ["slotsPerEpoch", 32, /Guest Beacon preset/],
  ["gloasEpoch", 6, /Unsupported fork setting/],
  ["settlementProgramCommitment", id("other program"), /Guest program commitment/],
]) {
  await assert.rejects(
    plan("wrong-guest-" + field, {
      ...external,
      guestHistory: { ...external.guestHistory, [field]: wrong },
    }),
    reason,
  );
}
await assert.rejects(
  plan("missed-upgrade", {
    ...external,
    upgradeTimestamps: [(await client.getBlock()).timestamp + 1n],
  }),
  /missing required settlement upgrade/,
);
await assert.rejects(
  plan("wrong-prefix-approval", { ...external, scheduleCommitment: zeroHash }),
  /independent schedule prefix approval/,
);
const wrongConfigVerifier = await deployAdapter(id("wrong configuration"));
await assert.rejects(
  plan("missing-program", { ...external, settlementProgram: undefined }),
  /production settlement program required/,
);
await assert.rejects(
  plan("development-verifier", { ...external, rangeVerifier: fixture.contracts.RangeVerifier }),
  /Foundry settlement failed/,
);
await assert.rejects(
  plan("wrong-range-config", { ...external, rangeVerifier: wrongConfigVerifier }),
  /Foundry settlement failed/,
);
await assert.rejects(
  plan("wrong-history-version", { ...external, historyVersion: 2 }),
  /independent proof configuration approval/,
);
await assert.rejects(
  plan("wrong-program-key", {
    ...external,
    settlementProgram: { ...external.settlementProgram, verificationKeyCommitment: zeroHash },
  }),
  /incomplete settlement program/,
);
// Validate the schedule directly, independently of a mismatched production verifier.
for (const [name, overrides] of Object.entries({
  "zero-initial": { initialProtocolVersion: 0 },
  "non-increasing-time": { upgradeTimestamps: [1000, 1000], upgradeVersions: [2, 3] },
  "noncontiguous-version": { upgradeTimestamps: [1000, 1100], upgradeVersions: [2, 4] },
})) {
  await assert.rejects(
    plan("wrong-" + name, { ...external, development: true, ...overrides }),
    /invalid (initial version|upgrade timestamp|upgrade version)/,
  );
}
for (const [name, overrides] of Object.entries({
  "initial-version": {
    initialProtocolVersion: 2,
    upgradeTimestamps: [announced, announced + 3600n],
    upgradeVersions: [3, 4],
  },
  program: {
    settlementProgram: { ...external.settlementProgram, aggregationProgramID: id("wrong program") },
  },
})) {
  await assert.rejects(
    plan("wrong-" + name, { ...external, ...overrides }),
    /independent proof configuration approval/,
  );
}
await assert.rejects(
  plan("wrong-verifier", {
    ...external,
    rangeVerifier: { ...external.rangeVerifier, codeHash: zeroHash },
  }),
  /Foundry settlement failed/,
);
assert.equal(await nonce(), external.nonce);
const independent = await plan("external", external);
assert.equal(independent.ownerActions.length, 2);
for (const [key, value] of Object.entries(expected)) assert.equal(independent.config[key], value);
assert.equal(independent.genesisBindings.HistoryVersion, 1);
assert.equal(independent.config.proofConfigHash, expected.proofConfigHash);
await assert.rejects(broadcast("external"), /must call setDAPublisher/);
assert(!existsSync(record("external")));
const journal = join(
  work,
  "external/broadcast/DeployL1.s.sol",
  String(chainId),
  "settlement-latest.json",
);
const incomplete = JSON.parse(readFileSync(journal));
incomplete.receipts.pop();
const partial = join(work, "partial.json");
writeFileSync(partial, JSON.stringify(incomplete));
await assert.rejects(
  run("export", join(work, "external"), { url, file: partial }),
  /missing broadcast receipt/,
);
assert(!existsSync(record("external")));
for (const { to, data } of independent.ownerActions) await send({ from: owner, to, data });
// Separate owner grants count only in a state with the approved governance still in place.
const transfer = (next) =>
  send({
    from: owner,
    to: independent.contracts.Settlement.address,
    data: encodeFunctionData({
      abi: parseAbi(["function transferOwnership(address)"]),
      functionName: "transferOwnership",
      args: [next],
    }),
  });
await transfer(deployer);
await assert.rejects(run("export", join(work, "external"), { url }), /pending owner/);
assert(!existsSync(record("external")));
await transfer(zeroAddress);
const verified = await run("export", join(work, "external"), { url, file: journal });
assert(verified.contracts.RangeVerifier.reused);
for (const [base, deployed, offset] of [
  [0, fixture, 4],
  [external.nonce, verified, 3],
]) {
  const { HistoryRegistryImplementation, HistoryRegistry, Settlement } = deployed.contracts;
  for (const [entry, position] of [
    [HistoryRegistryImplementation, 0],
    [HistoryRegistry, 1],
    [Settlement, offset],
  ]) {
    assert.equal(
      entry.address.toLowerCase(),
      getContractAddress({ from: deployer, nonce: BigInt(base + position) }).toLowerCase(),
    );
  }
  assert.equal(HistoryRegistry.adminOwner.toLowerCase(), upgradeOwner.toLowerCase());
}
assert.deepEqual(await run("export", join(work, "external"), { url }), verified);
const productionPlanPath = join(work, "external", "plan.json");
const productionPlan = readFileSync(productionPlanPath);
const missingProgram = JSON.parse(productionPlan);
delete missingProgram.config.settlementProgram;
const deploymentMismatches = [
  ["network", id("wrong Metis network"), /Settlement.network/],
  ["historyInstance", id("wrong history instance"), /HistoryRegistry.instance/],
  ["slotsPerEpoch", 32, /HistoryRegistry.slotsPerEpoch/],
];
try {
  for (const [field, value, message] of deploymentMismatches) {
    const altered = JSON.parse(productionPlan);
    altered.config[field] = value;
    // Even a matching local binding cannot replace the actual Registry instance.
    if (field === "historyInstance") altered.genesisBindings.HistoryInstance = value;
    assert.equal(settlementConfig(altered.config).proofConfigHash, expected.proofConfigHash);
    writeFileSync(productionPlanPath, JSON.stringify(altered));
    await assert.rejects(run("export", join(work, "external"), { url }), message);
  }
  for (const [field, value, message] of [
    ["HistoryInstance", id("substituted"), /Genesis history instance/],
    ["HistoryVersion", 2, /Genesis history version/],
  ]) {
    const altered = JSON.parse(productionPlan);
    altered.genesisBindings[field] = value;
    writeFileSync(productionPlanPath, JSON.stringify(altered));
    await assert.rejects(run("export", join(work, "external"), { url }), message);
  }
  const wrongApproval = JSON.parse(productionPlan);
  wrongApproval.config.proofConfigHash = id("substituted");
  writeFileSync(productionPlanPath, JSON.stringify(wrongApproval));
  await assert.rejects(
    run("export", join(work, "external"), { url }),
    /proofConfigHash differs from plan/,
  );
  writeFileSync(productionPlanPath, JSON.stringify(missingProgram));
  await assert.rejects(
    run("export", join(work, "external"), { url }),
    /production settlement program required/,
  );
} finally {
  writeFileSync(productionPlanPath, productionPlan);
}
const factory = "0x4e59b44847b379578588920cA78FbF26c0B4956C";
const bridge = {
  ...config,
  nonce: await nonce(),
  l2ChainId,
  l1OutboxInstance,
  l2OutboxInstance,
  l1BridgeVersion: 1,
  l2BridgeVersion: 1,
  genesisHeight: 0,
  settlementDirectory: join(work, "development"),
  settlement: fixture.contracts.Settlement.address,
  epochCapacity: 3,
  maxTargetGas: 160000,
  maxDataBytes: 4096,
  baseFee: 1,
  perByteFee: 1,
  perGasFee: 1,
  assetFee: 50000,
  registryOwner: owner,
  outboxOwner: config.owner,
  dispatcherOwner: owner,
  vaultOwner: owner,
  issuanceWei: "1000000000000000000",
  receiverCodeHash: id("receiver"),
  outboxCodeHash: id("outbox"),
  factoryCodeHash: keccak256(await client.getCode({ address: factory })),
  funding: { backingWei: 29 },
};
for (const [field, value, message] of [
  ["anchor", [id("different allocation"), ...bridge.anchor.slice(1)], /settlement anchor/],
  ["initialProtocolVersion", 2, /settlement initial protocol version/],
  ["upgradeVersions", [2], /incomplete protocol schedule/],
  ["upgradeTimestamps", [1000], /incomplete protocol schedule/],
  ["outboxDomain", id("foreign"), /settlement Outbox domain/],
]) {
  await assert.rejects(plan("wrong-" + field, { ...bridge, [field]: value }, "bridge"), message);
}
await plan("bridge-fixtures", bridge, "bridge");
const suite = await broadcast("bridge-fixtures");
const afterBridge = await nonce();
const retryBridge = await deployLocal("bridge", join(work, "bridge-fixtures"), bridge, sources, []);
assert.deepEqual(retryBridge.record, suite);
assert.equal(await nonce(), afterBridge);
assert.equal(
  await client.readContract({
    address: suite.contracts.METIS.address,
    abi: parseAbi(["function balanceOf(address) view returns (uint256)"]),
    functionName: "balanceOf",
    args: [suite.contracts.Escrow.address],
  }),
  29n,
);
// Simulate a restart before writing route files and a second restart after the
// business owner has changed both admission and prices. Export reads deployment state.
const hubABI = JSON.parse(readFileSync("contracts/out/L1BridgeHub.sol/L1BridgeHub.json")).abi;
const hub = suite.contracts.Hub.address;
for (const [functionName, args] of [
  ["setFees", [1n, 1n, 1n, 60000n]],
  ["setGenericLimits", [120000n, 1024n]],
]) {
  await send({
    from: bridge.owner,
    to: hub,
    data: encodeFunctionData({ abi: hubABI, functionName, args }),
  });
}
const addresses = record("bridge-fixtures");
renameSync(addresses, addresses + ".before-restart");
const resumed = await deployLocal("bridge", join(work, "bridge-fixtures"), bridge, sources, []);
assert.deepEqual(resumed.record, suite);
assert.deepEqual(JSON.parse(readFileSync(addresses)), suite);
assert.equal(await nonce(), afterBridge + 2);
for (const [functionName, expected] of [
  ["feeVersion", 2n],
  ["assetFee", 60000n],
  ["maxTargetGas", 120000n],
  ["maxDataBytes", 1024n],
]) {
  assert.equal(await client.readContract({ address: hub, abi: hubABI, functionName }), expected);
}
const rates = await client.getContractEvents({
  address: hub,
  abi: hubABI,
  eventName: "FeesChanged",
  fromBlock: 0n,
  strict: true,
});
assert.deepEqual(
  rates.map(({ args: r }) => [r.version, r.baseFee, r.bytePrice, r.gasPrice, r.assetFee]),
  [
    [1n, 1n, 1n, 1n, 50000n],
    [2n, 1n, 1n, 1n, 60000n],
  ],
);
const controller = keccak256(
  JSON.parse(readFileSync("contracts/out/LegacyTokenController.sol/LegacyTokenController.json"))
    .deployedBytecode.object,
);
const registryABI = JSON.parse(
  readFileSync("contracts/out/LegacyAssetMappingRegistry.sol/LegacyL1AssetMappingRegistry.json"),
).abi;
const escrowABI = parseAbi(["function lockedERC20(address) view returns(uint256)"]);
// A separate holder pays the predicted proxy before approval, preserving the deployer nonce.
// Two original contracts can be admitted. The third is still a funded liability.
const underlying = await deployContract(
  JSON.parse(readFileSync("contracts/out/DevelopmentERC20.sol/DevelopmentERC20.json")),
  ["Inherited", "OLD", owner],
);
const historical = JSON.parse(
  readFileSync("contracts/out/LegacyAsset.t.sol/HistoricalRepresentation.json"),
);
const originals = [];
for (let i = 0; i < 3; i++) {
  const original = await deployContract(historical, [underlying.address]);
  const supply = await client.readContract({
    address: original.address,
    abi: erc20Abi,
    functionName: "totalSupply",
  });
  assert.equal(supply, 100n);
  originals.push(original);
}
const existing = suite.contracts.METIS.address;
const pending = { address: owner, codeHash: id("inherited token") };
for (const { name, priorToken, inventory, approved, opening, prefunded = false } of [
  { name: "legacy-empty", priorToken: existing, inventory: [], approved: 0, opening: 0n },
  { name: "legacy-pending", priorToken: existing, inventory: [pending], approved: 0, opening: 0n },
  {
    name: "legacy-opening",
    priorToken: existing,
    inventory: [pending],
    approved: 1,
    opening: 9007199254740993n,
  },
  {
    name: "legacy-prefunded",
    priorToken: underlying.address,
    inventory: originals,
    approved: 2,
    opening: 300n,
    prefunded: true,
  },
]) {
  const start = await nonce();
  const predicted = (offset) => ({
    Account: getContractAddress({ from: deployer, nonce: BigInt(start + offset) }),
  });
  const escrow = predicted(1).Account;
  const balance = (account, blockHash) =>
    client.readContract({
      address: priorToken,
      abi: erc20Abi,
      functionName: "balanceOf",
      args: [account],
      blockHash,
      requireCanonical: true,
    });
  const fund = (from) =>
    send({
      from,
      to: priorToken,
      data: encodeFunctionData({
        abi: erc20Abi,
        functionName: "transfer",
        args: [escrow, opening],
      }),
    });
  let payment;
  if (prefunded) {
    const startBlock = (await client.getBlock()).hash;
    assert.equal(await balance(escrow, startBlock), 0n);
    payment = await fund(owner);
    const backing = payment.blockHash;
    assert.equal(
      await client.getCode({ address: escrow, blockHash: backing, requireCanonical: true }),
      undefined,
    );
    assert.equal(await balance(escrow, backing), 300n);
    assert.equal((await balance(owner, startBlock)) - (await balance(owner, backing)), 300n);
    assert.equal(await nonce(), start);
  }
  const l1CodeHash = keccak256(await client.getCode({ address: priorToken }));
  const decimals = await client.readContract({
    address: priorToken,
    abi: erc20Abi,
    functionName: "decimals",
  });
  const legacy = {
    approvedMappings: zeroHash,
    tokens: opening ? [priorToken] : [],
    amounts: opening ? [String(opening)] : [],
  };
  const manifest = {
    Instance: network,
    GenericBridge: {
      Escrow: predicted(1),
      Hub: predicted(3),
      Receiver: predicted(6),
      Registry: predicted(8),
      L1METISToken: predicted(11).Account,
    },
    Migration: {
      PreservedTokens: inventory.map(({ address }) => ({ L1Token: priorToken, L2Asset: address })),
      ApprovedMappings: zeroHash,
      AssetApprovals: inventory.slice(0, approved).map(({ address, codeHash }, i) => ({
        Registration: {
          L1Token: priorToken,
          L2Asset: address,
          Generation: i + 1,
          Directions: 3,
          Decimals: decimals,
          L1CodeHash: l1CodeHash,
          L2CodeHash: codeHash,
        },
        Funding: {
          LiabilityRoot: id("approved liabilities"),
          BackingBlockHash: payment?.blockHash ?? genesisHash,
          SettlementEvidence: id("approved evidence"),
          TotalLiability: opening,
          AttributableBacking: opening,
        },
      })),
    },
  };
  if (opening) {
    const { rows } = deriveLegacyLeaves(manifest, genesisHash, controller);
    const leaves = rows.map(({ leaf }) => leaf).sort();
    legacy.approvedMappings = manifest.Migration.ApprovedMappings =
      leaves.length === 1 ? leaves[0] : keccak256(concatHex(leaves));
    assert.throws(
      () => checkOpening({ ...legacy, amounts: [String(opening - 1n)] }, manifest),
      /below approved backing/,
    );
  }
  await plan(name, { ...bridge, legacy: checkOpening(legacy, manifest), nonce: start }, "bridge");
  const record = await broadcast(name);
  const address = record.contracts.Escrow.address;
  assert.equal(address.toLowerCase(), escrow.toLowerCase());
  const initial = (await client.getBlock()).hash;
  assert.equal(
    await client.readContract({
      address,
      abi: escrowABI,
      functionName: "lockedERC20",
      args: [priorToken],
      blockHash: initial,
      requireCanonical: true,
    }),
    opening,
  );
  assert.equal(await balance(address, initial), prefunded ? opening : 0n);
  assert.deepEqual(await run("export", join(work, name), { url }), record);
  const registry = record.contracts.Registry.address;
  const runtime = keccak256(await client.getCode({ address: registry }));
  const batch = legacyBatch(manifest, genesisHash, controller, priorToken);
  const preflight = (block) =>
    checkBatch(client, block, registry, owner, batch, legacy.approvedMappings, runtime);
  const simulatedFailure = /revert|InvalidMapping/i;
  const replace = (blockHash) =>
    client.call({
      account: owner,
      to: registry,
      blockHash,
      requireCanonical: true,
      data: encodeFunctionData({
        abi: registryABI,
        functionName: "register",
        args: [
          [
            [
              priorToken,
              upgradeOwner,
              approved + 1,
              3,
              decimals,
              l1CodeHash,
              id("standard representation"),
            ],
          ],
        ],
      }),
    });
  if (!inventory.length) await replace(initial);
  else await assert.rejects(replace(initial), simulatedFailure);
  if (!opening) {
    assert.equal(await preflight(initial), null);
    continue;
  }
  if (!prefunded) await assert.rejects(preflight(initial), simulatedFailure);
  payment ??= await fund(deployer);
  const funded = prefunded ? initial : payment.blockHash;
  const calls = await preflight(funded);
  assert.equal(calls.data, batch.data);
  const registration = await send({ from: owner, to: registry, data: calls.data });
  const advanced = registration.blockHash;
  assert.equal(registration.logs.length, approved);
  await assert.rejects(replace(advanced), simulatedFailure);
  await assert.rejects(preflight(advanced), simulatedFailure);
  assert.deepEqual(await preflight(funded), calls);
  if (!prefunded) await assert.rejects(preflight(initial), simulatedFailure);
  assert.equal(await balance(address, advanced), opening);
  assert.equal(batch.commitments.length, approved);
  for (const [i, commitment] of batch.commitments.entries()) {
    const [base, original, kind, precision, version, directions] = await client.readContract({
      address: registry,
      abi: registryABI,
      functionName: "route",
      args: [commitment],
      blockHash: advanced,
      requireCanonical: true,
    });
    assert.deepEqual(
      [base.toLowerCase(), original.toLowerCase(), kind, precision, version, directions],
      [priorToken.toLowerCase(), inventory[i].address.toLowerCase(), 4, decimals, i + 1, 3],
    );
  }
  writeFileSync(
    join(work, name, "opening.json"),
    stringifyProtocolJSON({
      manifest,
      opening,
      payment,
      initial,
      calls,
      registration,
      commitments: batch.commitments,
    }),
  );
}
const full = {
  ...bridge,
  upgradeTimestamps: external.upgradeTimestamps,
  upgradeVersions: external.upgradeVersions,
  development: false,
  nonce: await nonce(),
  settlementDirectory: join(work, "external"),
  settlement: verified.contracts.Settlement.address,
  metis: suite.contracts.METIS,
};
await assert.rejects(
  plan(
    "bridge-development-route",
    {
      ...full,
      settlementDirectory: join(work, "development"),
      settlement: fixture.contracts.Settlement.address,
    },
    "bridge",
  ),
  /production bridge requires a bound production Settlement configuration/,
);
// Actual protected transactions install V2 and V3 after a one-version deployment.
const additions = { upgradeTimestamps: [announced, announced + 3600n], upgradeVersions: [2, 3] };
const scheduled = { ...external, ...additions };
for (const [name, changes, error] of [
  ["removed", { upgradeVersions: [], upgradeTimestamps: [] }, /settlement upgrade versions/],
  ["moved", { upgradeTimestamps: [announced + 1n] }, /settlement upgrade timestamps/],
  ["wrong-version", { upgradeVersions: [3] }, /invalid upgrade version/],
]) {
  await assert.rejects(plan("bridge-" + name, { ...full, ...changes }, "bridge"), error);
}
const current = (await client.getBlock()).timestamp;
await assert.rejects(
  plan(
    "bridge-missing",
    {
      ...bridge,
      nonce: await nonce(),
      upgradeVersions: [2],
      upgradeTimestamps: [current + 1n],
    },
    "bridge",
  ),
  /missing required settlement upgrade/,
);
// Governance can extend an originally empty registration after both deployments.
// A fresh plan must see the new entry. The frozen V1 bridge export must not.
const governanceReceipts = [];
async function submit({ from, to, data }) {
  const receipt = await send({ from, to, data });
  if (to === fixture.contracts.Settlement.address || to === verified.contracts.Settlement.address) {
    const call = decodeFunctionData({ abi: settlementABI, data });
    assert.equal(receipt.logs.length, 1);
    const event = decodeEventLog({ abi: settlementABI, ...receipt.logs[0] });
    if (call.functionName === "approveProofConfig") {
      const [version, historyVersion, { verifier, configHash }, program] = call.args;
      assert.equal(event.eventName, "ProofConfigInstalled");
      assert.deepEqual(event.args, { version, historyVersion, verifier, configHash, program });
    } else if (call.functionName === "disableProofConfig") {
      assert.equal(event.eventName, "ProofConfigDisabled");
      assert.equal(event.args.proofConfigHash, call.args[0]);
    } else {
      assert.equal(event.eventName, "ProtocolUpgradeAppended");
      assert.deepEqual(event.args, call.args[0]);
    }
  }
  governanceReceipts.push({ from, to, data, receipt });
  return receipt.transactionHash;
}
const settlementABI = JSON.parse(
  readFileSync("contracts/out/L1Settlement.sol/L1Settlement.json"),
).abi;
const developmentP2 = settlementConfig({ ...config, ...additions }, 2).proofConfigHash;
for (const [functionName, args] of [
  [
    "approveProofConfig",
    [
      2,
      1,
      { verifier: fixture.contracts.RangeVerifier.address, configHash: developmentP2 },
      zeroHash,
    ],
  ],
  ["appendUpgrade", [{ timestamp: announced, version: 2 }, developmentP2]],
]) {
  await submit({
    from: upgradeOwner,
    to: fixture.contracts.Settlement.address,
    data: encodeFunctionData({ abi: settlementABI, functionName, args }),
  });
}
await assert.rejects(
  plan("bridge-unregistered", { ...bridge, nonce: await nonce() }, "bridge"),
  /unregistered on-chain upgrade/,
);
assert.deepEqual(await run("export", join(work, "bridge-fixtures"), { url }), suite);
const settlementDir = full.settlementDirectory;
const approvals = [];
const governance = (approval, action, settings = scheduled) =>
  upgradeAction(client, settlementDir, settings, approval, action);
// Rotate a program and verifier independently of both schedules. The original remains
// approved. A disabled key cannot be reused, even with the same adapter and program.
const revisedProgram = {
  ...external.settlementProgram,
  verificationKeyCommitment: id("revised key"),
};
const revised = settlementConfig({ ...scheduled, settlementProgram: revisedProgram });
const amended = {
  ...external,
  version: 1,
  settlementProgram: revisedProgram,
  proofConfigHash: revised.proofConfigHash,
  guestHistory: {
    ...external.guestHistory,
    settlementProgramCommitment: revised.settlementProgramCommitment,
  },
  rangeVerifier: await deployAdapter(revised.proofConfigHash),
};
assert.notEqual(amended.proofConfigHash, external.proofConfigHash);
await submit(await governance(amended, "plan-proof"));
await governance({ ...external, version: 1 }, "verify-proof");
await governance(amended, "verify-proof");
await assert.rejects(
  governance({ ...amended, upgradeOwner: owner }, "plan-disable"),
  /Unauthorized/,
);
await submit(await governance(amended, "plan-disable"));
const disabled = await governance(amended, "verify-disable");
assert.equal(disabled.version, 1);
assert.equal(disabled.historyVersion, 1);
assert.equal(disabled.verifier.toLowerCase(), amended.rangeVerifier.address.toLowerCase());
await assert.rejects(governance(amended, "plan-proof"), /InvalidRange/);
await assert.rejects(governance(amended, "plan-disable"), /InvalidRange/);
await governance({ ...external, version: 1 }, "verify-proof");
for (const version of [2, 3]) {
  const expectedVersion = settlementConfig(scheduled, version);
  const approval = {
    version,
    historyVersion: 1,
    settlementProgram: external.settlementProgram,
    guestHistory: external.guestHistory,
    upgradeOwner,
    ...expectedVersion,
    rangeVerifier: await deployAdapter(expectedVersion.proofConfigHash),
  };
  const prepare = (a) => governance(a, "plan-upgrade");
  await assert.rejects(prepare(approval), /unapproved proof route/);
  await assert.rejects(
    governance({ ...approval, upgradeOwner: owner }, "plan-proof"),
    /Unauthorized/,
  );
  const approveHash = await submit(await governance(approval, "plan-proof"));
  console.log("Approved proof pair", version, 1, approveHash);
  await governance(approval, "verify-proof");
  await assert.rejects(governance(approval, "plan-proof"), /InvalidRange/);
  await assert.rejects(prepare({ ...approval, upgradeOwner: owner }), /Unauthorized/);
  await assert.rejects(
    prepare({ ...approval, scheduleCommitment: zeroHash }),
    /schedule prefix approval/,
  );
  await assert.rejects(
    prepare({ ...approval, rangeVerifier: external.rangeVerifier }),
    /unapproved proof route/,
  );
  await assert.rejects(
    governance({ ...approval, rangeVerifier: external.rangeVerifier }, "plan-proof"),
    /verifier configuration/,
  );
  await assert.rejects(
    governance(approval, "plan-upgrade", {
      ...scheduled,
      approvedSettlementInstance: id("wrong instance"),
    }),
    /Genesis settlement instance/,
  );
  if (version === 2) {
    for (const [field, value, message] of deploymentMismatches)
      await assert.rejects(
        governance(approval, "plan-upgrade", { ...scheduled, [field]: value }),
        field === "network" ? /unexpected network/ : message,
      );
    await assert.rejects(
      governance(approval, "plan-upgrade", { ...scheduled, nonce: scheduled.nonce + 1 }),
      /predicted HistoryRegistry/,
    );
    const moved = { ...scheduled, upgradeTimestamps: [announced + 1n, announced + 3600n] };
    await assert.rejects(
      governance({ ...approval, ...settlementConfig(moved, version) }, "plan-upgrade", moved),
      /settlement upgrade timestamps/,
    );
  }
  const hash = await submit(await prepare(approval));
  await assert.rejects(prepare(approval), /unexpected upgrade position/);
  approvals.push(approval);
  for (const old of approvals) await governance(old, "verify-upgrade");
  if (version === 2) {
    // The matching V2 is already installed. The client can approve a future V3
    // without changing Settlement's original V1 deployment record.
    await plan("bridge", { ...full, ...additions }, "bridge");
    await plan("bridge-stale", full, "bridge");
    await plan(
      "bridge-wrong-date",
      {
        ...full,
        ...additions,
        upgradeTimestamps: [announced, announced + 3601n],
      },
      "bridge",
    );
  }
  console.log(
    "Installed proof route",
    version,
    hash,
    expectedVersion.proofConfigHash,
    expectedVersion.scheduleCommitment,
  );
}
await assert.rejects(broadcast("bridge-stale"), /unregistered on-chain upgrade/);
await assert.rejects(broadcast("bridge-wrong-date"), /on-chain prefix differs/);
assert.equal(await nonce(), full.nonce);
const result = await broadcast("bridge");
assert(result.contracts.NativeTransfer.reused && result.contracts.METIS.reused);
assert(!("DevelopmentERC20" in result.contracts));
assert.deepEqual(result.contracts.Settlement, verified.contracts.Settlement);
// Prepare the new Registry rules separately from the three Metis versions.
const historyImplementation = {
  ...(await deployContract(
    JSON.parse(readFileSync("contracts/out/HistoryRegistry.sol/HistoryRegistry.json")),
    [genesisHash, external.historyInstance, 8n, 2],
  )),
  slotsPerEpoch: 8,
};
const historyRoutes = [];
const targetHistory = { historyVersion: 2, upgradeOwner, historyImplementation };
const upgrade = { ...targetHistory, historyRoutes };
const h2Program = {
  ...external.settlementProgram,
  childProgramsCommitment: id("reviewed H2 history program"),
};
await assert.rejects(governance(upgrade, "plan-history"), /incomplete history proof routes/);
for (const version of [1, 2, 3]) {
  const profile = settlementConfig(
    { ...scheduled, historyVersion: 2, settlementProgram: h2Program },
    version,
  );
  const route = {
    ...targetHistory,
    version,
    settlementProgram: h2Program,
    ...profile,
    guestHistory: {
      ...external.guestHistory,
      historyVersion: 2,
      settlementProgramCommitment: profile.settlementProgramCommitment,
    },
    rangeVerifier: await deployAdapter(profile.proofConfigHash),
  };
  assert.notEqual(route.proofConfigHash, settlementConfig(scheduled, version).proofConfigHash);
  await assert.rejects(
    governance({ ...route, guestHistory: external.guestHistory }, "plan-proof"),
    /Guest history version/,
  );
  await assert.rejects(
    governance(
      { ...route, guestHistory: { ...route.guestHistory, slotsPerEpoch: 32 } },
      "plan-proof",
    ),
    /Guest Beacon preset/,
  );
  const hash = await submit(await governance(route, "plan-proof"));
  console.log("Approved proof pair", version, 2, hash);
  await governance(route, "verify-proof");
  historyRoutes.push(route);
}
await assert.rejects(
  governance({ ...upgrade, upgradeOwner: owner }, "plan-history"),
  /Registry upgrade owner/,
);
await assert.rejects(
  governance(
    { ...upgrade, historyImplementation: { ...historyImplementation, slotsPerEpoch: 32 } },
    "plan-history",
  ),
  /HistoryRegistry.slotsPerEpoch/,
);
await assert.rejects(
  governance(
    { ...upgrade, historyRoutes: [...historyRoutes.slice(0, 2), historyRoutes[0]] },
    "plan-history",
  ),
  /wrong history protocol version/,
);
const historyTx = await submit(await governance(upgrade, "plan-history"));
console.log("Upgraded HistoryRegistry", historyTx);
await governance(upgrade, "verify-history");
// Reuse the approval after a settlement crossing the first activation.
// Only the Accepted watermark is simulated. versionAt and all proof route
// reads go to the installed contracts.
const advanced = {
  ...client,
  readContract: (call) =>
    call.functionName === "latestAcceptedExecutionTime"
      ? BigInt(scheduled.upgradeTimestamps[0])
      : client.readContract(call),
};
const verifyAdvanced = (routes) =>
  upgradeAction(
    advanced,
    settlementDir,
    scheduled,
    { ...upgrade, historyRoutes: routes },
    "verify-history",
  );
await verifyAdvanced(historyRoutes);
await verifyAdvanced(historyRoutes.slice(1));
await assert.rejects(verifyAdvanced(historyRoutes.slice(2)), /incomplete history proof routes/);
await assert.rejects(verifyAdvanced(historyRoutes.slice(0, 2)), /wrong history protocol version/);
await assert.rejects(verifyAdvanced(historyRoutes.toReversed()), /wrong history protocol version/);
await assert.rejects(governance(upgrade, "plan-history"), /unexpected history upgrade position/);
for (const old of approvals) await governance(old, "verify-upgrade");
await governance({ ...external, version: 1 }, "verify-proof");
for (const route of historyRoutes) await governance(route, "verify-proof");
// Keep a replacement for delayed V2/H1 work before disabling the adapter
// used at activation. Re-auditing the frozen V2 prefix must still succeed.
const replacement = settlementConfig({ ...scheduled, settlementProgram: revisedProgram }, 2);
const replacementRoute = {
  ...amended,
  ...replacement,
  version: 2,
  rangeVerifier: await deployAdapter(replacement.proofConfigHash),
};
await submit(await governance(replacementRoute, "plan-proof"));
await submit(await governance(approvals[0], "plan-disable"));
await governance(approvals[0], "verify-disable");
await assert.rejects(governance(approvals[0], "verify-proof"), /disabled proof route/);
await governance(approvals[0], "verify-upgrade");
await governance(replacementRoute, "verify-proof");
writeFileSync(join(work, "governance-receipts.json"), stringifyProtocolJSON(governanceReceipts));
// Re-export at the original receipt blocks. Later appends must not rewrite any Genesis approval.
assert.deepEqual(await run("export", join(work, "external"), { url }), verified);
assert.deepEqual(await run("export", join(work, "bridge"), { url }), result);
// Disconnect the submission path after one mined transaction. Foundry must resume
// from the confirmed prefix and keep its original creation receipt.
const recovery = join(work, "recovery");
const recoveryNonce = await nonce();
const publisher = privateKeyToAccount(generatePrivateKey());
const recoveryConfig = {
  ...config,
  nonce: recoveryNonce,
  provers: [accounts.prover.address],
  publishers: [publisher.address],
  funding: {
    upgradeOwnerWei: 7,
    proverWei: 19,
    publisherWei: 11,
    registrar: accounts.registrar.address,
    registrarWei: 23,
  },
};
const recipients = [accounts.upgradeOwner, accounts.prover, accounts.registrar, publisher];
assert.equal(
  new Set([accounts.deployer, accounts.devnetOwner, ...recipients].map((a) => a.address)).size,
  6,
);
const balances = () =>
  Promise.all(recipients.map(({ address }) => client.getBalance({ address, cacheTime: 0 })));
const balanceBefore = await balances();
await plan("recovery", recoveryConfig);
let sent = 0;
let historyPruned = false;
let laggingHash;

const proxy = createServer(async (req, res) => {
  const chunks = [];
  for await (const chunk of req) chunks.push(chunk);
  const body = Buffer.concat(chunks);
  const message = JSON.parse(body);
  res.setHeader("content-type", "application/json");
  if (message.method === "eth_getTransactionReceipt" && message.params[0] === laggingHash) {
    if (req.url === "/archive") laggingHash = undefined;
    res.end(JSON.stringify({ jsonrpc: "2.0", id: message.id, result: null }));
    return;
  }
  const unavailable =
    historyPruned && message.method === "eth_getCode" && message.params[1].startsWith("0x");
  if (unavailable || (message.method === "eth_sendRawTransaction" && sent++ > 0)) {
    res.end(
      JSON.stringify({
        jsonrpc: "2.0",
        id: message.id,
        error: {
          code: -32000,
          message: unavailable
            ? "historical state unavailable on el0"
            : "injected submission interruption",
        },
      }),
    );
    return;
  }
  const upstream = await fetch(url, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body,
  });
  res.end(await upstream.text());
});
proxy.listen(0, "127.0.0.1");
await once(proxy, "listening");
try {
  const interruptBroadcast = async () => {
    const child = spawn(
      process.execPath,
      [
        "tools/deployment/l1.mjs",
        "broadcast",
        recovery,
        "--private-key",
        "0x" + Buffer.from(accounts.deployer.getHdKey().privateKey).toString("hex"),
        "--slow",
      ],
      {
        env: { ...process.env, L1_RPC_URL: "http://127.0.0.1:" + proxy.address().port },
        stdio: "inherit",
      },
    );
    return (await once(child, "exit"))[0];
  };
  assert.notEqual(await interruptBroadcast(), 0);
  assert.equal(await nonce(), recoveryNonce + 1);
  assert(!existsSync(record("recovery")));
  const partialJournal = join(
    recovery,
    "broadcast/DeployL1.s.sol",
    String(chainId),
    "settlement-latest.json",
  );
  const first = JSON.parse(readFileSync(partialJournal)).transactions[0].hash;
  assert(first);
  const completed = await deployLocal("settlement", recovery, recoveryConfig, sources, [
    "--private-key",
    "0x" + Buffer.from(accounts.deployer.getHdKey().privateKey).toString("hex"),
    "--slow",
  ]);
  const completedNonce = await nonce();
  const endpoint = "http://127.0.0.1:" + proxy.address().port;
  // The archive may still be importing the Settlement block when Bridge planning starts.
  laggingHash = suite.contracts.Settlement.transactionHash;
  assert(laggingHash);
  await assert.rejects(
    deployLocal(
      "bridge",
      join(work, "lagging-plan"),
      { ...bridge, outboxDomain: zeroHash },
      { el0: url, el1: endpoint + "/archive" },
      [],
    ),
    /settlement Outbox domain/,
  );
  assert.equal(laggingHash, undefined);
  laggingHash = first;
  await assert.rejects(
    deployLocal(
      "settlement",
      recovery,
      recoveryConfig,
      { el0: url, el1: endpoint + "/stalled" },
      [],
    ),
    { name: "WaitForTransactionReceiptTimeoutError" },
  );
  laggingHash = undefined;
  // A delayed retry must still verify both completed journals at their original blocks.
  historyPruned = true;

  await assert.rejects(
    deployLocal("settlement", recovery, recoveryConfig, { el0: endpoint, el1: endpoint }, []),
    /historical state unavailable on el0/,
  );
  const delayed = { el0: endpoint, el1: url };
  const settlementExport = await deployLocal("settlement", recovery, recoveryConfig, delayed, []);
  assert.deepEqual(settlementExport.record, completed.record);
  const bridgeExport = await deployLocal(
    "bridge",
    join(work, "bridge-fixtures"),
    bridge,
    delayed,
    [],
  );
  assert.deepEqual(bridgeExport.record, suite);
  // A new bridge plan also has to read the old Settlement block before validating its domain.
  await assert.rejects(
    deployLocal(
      "bridge",
      join(work, "delayed-plan"),
      { ...bridge, outboxDomain: zeroHash },
      delayed,
      [],
    ),
    /settlement Outbox domain/,
  );
  assert.equal(await nonce(), completedNonce);
  assert.deepEqual(
    (await balances()).map((v, i) => v - balanceBefore[i]),
    [7n, 19n, 23n, 11n],
  );
  const recovered = JSON.parse(readFileSync(record("recovery")));
  assert.equal(recovered.contracts.HistoryRegistryImplementation.transactionHash, first);
  assert.notEqual(recovered.contracts.HistoryRegistry.transactionHash, first);
  assert.equal(
    recovered.contracts.HistoryRegistry.implementation.toLowerCase(),
    recovered.contracts.HistoryRegistryImplementation.address.toLowerCase(),
  );
} finally {
  proxy.close();
}
console.log(
  "Verified external governance, dependency reuse, fail-closed plans, receipt export and interrupted broadcast recovery.",
);
