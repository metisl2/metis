// Run from the repository root. Each directory owns one stage and its Foundry journal.
import { bridgeSourceDomain } from "@metisl2/sdk/bridge";
import { requireGenesisForks } from "../l1/preset.mjs";
import { genesisConfig } from "./genesis.mjs";
import { blobRootDomain } from "../da/blob-coverage.mjs";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import {
  copyFileSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  renameSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { join, resolve } from "node:path";
import { pathToFileURL } from "node:url";
import {
  createPublicClient,
  encodeAbiParameters,
  encodeFunctionData,
  getAddress,
  getContractAddress,
  http,
  keccak256,
  parseAbi,
  stringToHex,
  slice,
  toHex,
  zeroAddress,
  zeroHash,
  parseAbiParameters,
} from "viem";
import { verifySettlementLayout } from "../da/accepted-layout.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "../da/protocol-json.mjs";

const json = (path) => parseProtocolJSON(readFileSync(path));
const addr = (value) => getAddress(value.toLowerCase());
export const implementationSlot =
  "0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc";

const adminSlot = toHex(BigInt(keccak256(stringToHex("eip1967.proxy.admin"))) - 1n, { size: 32 });
const domain = (name) => keccak256(stringToHex(name));

function settlementInstance(c, proxy) {
  return keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,uint256,bytes32,address"), [
      domain("METIS_SETTLEMENT_INSTANCE_V1"),
      BigInt(c.chainId),
      c.genesisHash,
      proxy,
    ]),
  );
}

function settlementProgramCommitment(c) {
  if (c.development && !c.settlementProgram) return zeroHash;
  assert(c.settlementProgram, "production settlement program required");
  const program = [
    c.settlementProgram.aggregationProgramID,
    c.settlementProgram.childProgramsCommitment,
    c.settlementProgram.verificationKeyCommitment,
    c.settlementProgram.backendJournalSchema,
  ];
  assert(
    program.every((id) => id && id !== zeroHash),
    "incomplete settlement program",
  );
  return keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,bytes32,bytes32,bytes32,bytes32"), [
      domain("METIS_SETTLEMENT_PROGRAM_V1"),
      ...program,
    ]),
  );
}

function validateSchedule(c) {
  assert.equal(
    c.upgradeTimestamps.length,
    c.upgradeVersions.length,
    "incomplete protocol schedule",
  );
  assert(
    Number.isInteger(c.initialProtocolVersion) &&
      c.initialProtocolVersion > 0 &&
      c.initialProtocolVersion <= 0xffffffff,
    "invalid initial version",
  );
  let previous = 0n;
  for (const [i, time] of c.upgradeTimestamps.entries()) {
    assert(
      BigInt(time) > previous && BigInt(time) <= 0xffffffffffffffffn,
      "invalid upgrade timestamp",
    );
    assert(
      c.upgradeVersions[i] === c.initialProtocolVersion + i + 1 &&
        c.upgradeVersions[i] <= 0xffffffff,
      "invalid upgrade version",
    );
    previous = BigInt(time);
  }
}

// The original release can already contain approved future entries, even though
// the initializer installs only V1. Later releases must preserve all of them.
function checkScheduleExtension(initial, current) {
  assert.equal(
    current.initialProtocolVersion,
    initial.initialProtocolVersion,
    "settlement initial protocol version",
  );
  const n = initial.upgradeVersions.length;
  assert.deepEqual(
    current.upgradeVersions.slice(0, n),
    initial.upgradeVersions,
    "settlement upgrade versions",
  );
  assert.deepEqual(
    current.upgradeTimestamps.slice(0, n).map(BigInt),
    initial.upgradeTimestamps.map(BigInt),
    "settlement upgrade timestamps",
  );
}

async function checkInstalledPrefix(read, c, count) {
  assert(count <= c.upgradeVersions.length, "unregistered on-chain upgrade");
  for (let i = 0; i < count; ++i)
    assert.deepEqual(
      await read("upgrades", [BigInt(i)]),
      [BigInt(c.upgradeTimestamps[i]), c.upgradeVersions[i]],
      "on-chain prefix differs",
    );
}

// A registered suffix can await governance only while appendUpgrade can still
// install its first entry. All later timestamps are strictly increasing.
function checkPendingUpgrade(c, count, timestamp, latestAccepted) {
  const next = BigInt(c.upgradeTimestamps[count]);
  assert(next > timestamp + 1n && next > latestAccepted, "missing required settlement upgrade");
}

// The 256-byte proof profile binds versions and program artifacts. The network, instance,
// approved schedule prefix and registered checkpoint are separate journal words.
export function settlementConfig(c, version = c.initialProtocolVersion) {
  validateSchedule(c);
  const count = version - c.initialProtocolVersion;
  assert(
    Number.isInteger(count) && count >= 0 && count <= c.upgradeVersions.length,
    "version not in plan",
  );
  const schedule = keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,uint32,(uint64,uint32)[]"), [
      domain("METIS_SOURCE_PROFILE_SCHEDULE_V1"),
      c.initialProtocolVersion,
      c.upgradeTimestamps
        .slice(0, count)
        .map((timestamp, i) => [BigInt(timestamp), c.upgradeVersions[i]]),
    ]),
  );
  return { ...proofProfile(c, version), scheduleCommitment: schedule };
}

// A version pair can be reviewed and installed before an activation date is selected.
function proofProfile(c, version) {
  assert(
    Number.isInteger(version) && version > 0 && version <= 0xffffffff,
    "invalid protocol version",
  );
  assert(
    Number.isInteger(c.historyVersion) && c.historyVersion > 0 && c.historyVersion <= 0xffffffff,
    "invalid history version",
  );
  const commitment = settlementProgramCommitment(c);
  const configHash = keccak256(
    encodeAbiParameters(
      parseAbiParameters("bytes32,uint32,uint32,bytes32,bytes32,uint32,bytes32,bytes32"),
      [
        domain("METIS_SETTLEMENT_PROFILE_CONFIG_V1"),
        version,
        1, // Shipped Blob codec.
        domain("METIS_DA_BLOB_KZG_V1"),
        blobRootDomain,
        c.historyVersion,
        commitment,
        domain("METIS_SETTLEMENT_PUBLIC_VALUES_V2"),
      ],
    ),
  );
  return {
    proofConfigHash: configHash,
    settlementProgramCommitment: commitment,
  };
}

// Compare independently reviewed Guest metadata with the actual deployment parameters.
// Never populate this approval from a Registry getter or the deployment settings.
function checkGuestHistory(guest, c, commitment) {
  assert(guest, "independent Guest history approval required");
  requireGenesisForks(guest);
  assert.equal(guest.genesisHash, c.genesisHash, "Guest Ethereum genesis");
  assert.equal(guest.historyVersion, c.historyVersion, "Guest history version");
  assert.equal(BigInt(guest.slotsPerEpoch), BigInt(c.slotsPerEpoch), "Guest Beacon preset");
  assert.equal(guest.settlementProgramCommitment, commitment, "Guest program commitment");
}

// DeployL1 creates the HistoryRegistry implementation and then its proxy.
function historyProxy(config) {
  return getContractAddress({ from: config.deployer, nonce: BigInt(config.nonce) + 1n });
}

export function deriveSettlement(config, version = config.initialProtocolVersion) {
  const predictedHistoryRegistry = historyProxy(config);
  return {
    predictedHistoryRegistry,
    ...settlementConfig(config, version),
  };
}

function preparedConfig(stage, config) {
  return stage === "settlement" ? { ...config, ...settlementConfig(config) } : config;
}

const proxies = {
  Settlement: "L1Settlement",
  HistoryRegistry: "HistoryRegistry",
  Hub: "L1BridgeHub",
  Dispatcher: "L1BridgeDispatcher",
  Escrow: "L1BridgeEscrow",
  Registry: "L1AssetMappingRegistry",
};
function save(path, value) {
  if (existsSync(path)) {
    assert.deepEqual(json(path), value, `existing record differs: ${path}`);
    return;
  }
  const tmp = path + ".tmp-" + process.pid;
  writeFileSync(tmp, stringifyProtocolJSON(value) + "\n", { flag: "wx" });
  renameSync(tmp, path);
}
function journal(dir, stage, id, dry) {
  const root = join(dir, "broadcast", "DeployL1.s.sol", String(id));
  return join(root, ...(dry ? ["dry-run"] : []), stage + "-latest.json");
}

function plannedTransactions(journal) {
  return journal.transactions.map(({ transaction: t }) => ({
    from: t.from,
    nonce: t.nonce,
    to: t.to ?? null,
    value: t.value ?? "0x0",
    input: t.input ?? t.data,
  }));
}

async function network(client, c) {
  assert.equal(await client.getChainId(), Number(c.chainId), "wrong L1 chain ID");
  assert.equal(
    (await client.getBlock({ blockNumber: 0n })).hash,
    c.genesisHash,
    "wrong L1 genesis",
  );
}

// A verifier release is reusable across deployments. Check the selected Registry's actual
// preset alongside its identity at the same block as the Settlement route.
async function checkHistoryRegistry(client, address, blockNumber, c, rules = c) {
  const abi = json("contracts/out/HistoryRegistry.sol/HistoryRegistry.json").abi;
  const fields = {
    network: c.genesisHash,
    instance: c.historyInstance,
  };
  if (rules)
    Object.assign(fields, {
      historyVersion: rules.historyVersion,
      slotsPerEpoch: BigInt(rules.slotsPerEpoch),
    });
  for (const [functionName, expected] of Object.entries(fields)) {
    const actual = await client.readContract({ address, abi, functionName, blockNumber });
    assert.equal(actual, expected, "HistoryRegistry." + functionName);
  }
}

async function state(
  client,
  plan,
  contracts,
  blockNumber,
  { verifyGrants = true, bridgeSchedule } = {},
) {
  const { config: c, stage, genesisBindings } = plan;
  const read = (name, artifact, fn, args = []) =>
    client.readContract({
      blockNumber,
      address: contracts[name].address,
      abi: json(
        `contracts/out/${artifact.replace(/^(Legacy)?L1AssetMappingRegistry$/, "$1AssetMappingRegistry")}.sol/${artifact}.json`,
      ).abi,
      functionName: fn,
      args,
    });
  const equal = (actual, expected, field) =>
    assert.equal(String(actual).toLowerCase(), String(expected).toLowerCase(), field);
  for (const [name, item] of Object.entries(contracts)) {
    const code = await client.getCode({ address: item.address, blockNumber });
    assert(code && keccak256(code) === item.codeHash, name + " runtime");
    if (!proxies[name]) continue;
    const slot = async (key) =>
      addr(
        "0x" +
          (await client.getStorageAt({ address: item.address, slot: key, blockNumber })).slice(-40),
      );
    const implementation = await slot(implementationSlot);
    // This OZ proxy creates its own ProxyAdmin before any other CREATE.
    const admin = getContractAddress({ from: item.address, nonce: 1n });
    const { immutableReferences } = json(
      "contracts/out/TransparentUpgradeableProxy.sol/TransparentUpgradeableProxy.default.json",
    ).deployedBytecode;
    const refs = Object.values(immutableReferences).flat();
    assert(refs.length, "missing proxy runtime admin");
    for (const { start, length } of refs)
      equal(BigInt(slice(code, start, start + length)), BigInt(admin), name + " runtime admin");
    equal(await slot(adminSlot), admin, name + " admin slot");
    const owner = await client.readContract({
      blockNumber,
      address: admin,
      abi: parseAbi(["function owner() view returns(address)"]),
      functionName: "owner",
    });
    equal(implementation, contracts[name + "Implementation"].address, name + " implementation");
    equal(owner, c.upgradeOwner, name + " upgrade owner");
    if (name !== "Escrow" && name !== "HistoryRegistry") {
      const business = {
        Registry: c.registryOwner,
        Hub: c.outboxOwner,
        Dispatcher: c.dispatcherOwner,
        Settlement: c.owner,
      };
      equal(await read(name, proxies[name], "owner"), business[name], name + " business owner");
      equal(await read(name, proxies[name], "pendingOwner"), zeroAddress, name + " pending owner");
    }
    const adminCode = await client.getCode({ address: admin, blockNumber });
    equal(
      adminCode,
      json("contracts/out/ProxyAdmin.sol/ProxyAdmin.default.json").deployedBytecode.object,
      name + " ProxyAdmin code",
    );
    Object.assign(item, { implementation, admin, adminOwner: owner });
  }
  const check = async (name, artifact, fn, expected, args = []) =>
    equal(await read(name, artifact, fn, args), expected, name + "." + fn);
  if (stage === "settlement") {
    await checkHistoryRegistry(client, contracts.HistoryRegistry.address, blockNumber, c);
    for (const [fn, expected] of Object.entries({
      settlementInstance: genesisBindings.SettlementInstance,
      network: c.network,
      historyRegistry: contracts.HistoryRegistry.address,
      development: c.development,
      outboxDomain: c.outboxDomain,
    }))
      await check("Settlement", "L1Settlement", fn, expected);
    await check("Settlement", "L1Settlement", "genesisAnchor", c.anchor);
    await check("Settlement", "L1Settlement", "initialProtocolVersion", c.initialProtocolVersion);
    // Original deployment and grant receipts precede any governance append.
    const readSettlement = (fn, args) => read("Settlement", "L1Settlement", fn, args);
    const count = Number(await readSettlement("upgradeCount"));
    if (bridgeSchedule) await checkInstalledPrefix(readSettlement, bridgeSchedule, count);
    else assert.equal(count, 0, "Settlement.upgradeCount");
    const approved = bridgeSchedule ?? c;
    if (count < approved.upgradeVersions.length)
      checkPendingUpgrade(
        approved,
        count,
        (await client.getBlock({ blockNumber })).timestamp,
        await readSettlement("latestAcceptedExecutionTime"),
      );
    const derived = settlementConfig(c);
    for (const [name, expected] of Object.entries(derived)) equal(c[name], expected, name);
    await check(
      "Settlement",
      "L1Settlement",
      "proofConfigs",
      [contracts.RangeVerifier.address, c.initialProtocolVersion, c.historyVersion, true],
      [derived.proofConfigHash],
    );
    await check("Settlement", "L1Settlement", "scheduleCommitments", derived.scheduleCommitment, [
      c.initialProtocolVersion,
    ]);
    if (!c.development) {
      checkGuestHistory(c.guestHistory, c, derived.settlementProgramCommitment);
      const actual = await client.readContract({
        blockNumber,
        address: contracts.RangeVerifier.address,
        abi: parseAbi(["function proofConfigHash() view returns (bytes32)"]),
        functionName: "proofConfigHash",
      });
      equal(actual, derived.proofConfigHash, "RangeVerifier configuration");
    }
    if (!verifyGrants) return;
    for (const [list, fn, setter] of [
      [c.publishers, "authorizedDAPublishers", "setDAPublisher"],
      [c.provers, "authorizedProvers", "setProver"],
    ])
      for (const who of list)
        assert(
          await read("Settlement", "L1Settlement", fn, [who]),
          `owner ${c.owner} must call ${setter}(${who},true) on ${contracts.Settlement.address}`,
        );
  } else {
    const addresses = json("spec/protocol/v1.json").SystemAddresses;
    const sourceDomain = bridgeSourceDomain({
      sourceChainId: BigInt(c.chainId),
      sourceNetworkInstanceId: c.genesisHash,
      targetChainId: BigInt(c.l2ChainId),
      targetNetworkInstanceId: c.network,
      outboxInstanceId: c.l1OutboxInstance,
      bridgeVersion: c.l1BridgeVersion,
      direction: 0,
    });
    if (c.development) {
      await check("METIS", "DevelopmentMETIS", "totalSupply", c.issuanceWei);
      if (c.funding?.backingWei !== undefined)
        await check("METIS", "DevelopmentMETIS", "balanceOf", c.funding.backingWei, [
          contracts.Escrow.address,
        ]);
    }
    for (const [name, artifact, fn, expected] of [
      ["Hub", "L1BridgeHub", "sourceDomain", sourceDomain],
      ["Hub", "L1BridgeHub", "receiver", addresses.L2BridgeDispatcher],
      ["Hub", "L1BridgeHub", "genesisExecutionHeight", c.genesisHeight],
      ["Dispatcher", "L1BridgeDispatcher", "sourceDomain", c.outboxDomain],
      ["Dispatcher", "L1BridgeDispatcher", "outbox", addresses.L2Outbox],
      ["Dispatcher", "L1BridgeDispatcher", "genesisExecutionHeight", c.genesisHeight],
      ["Hub", "L1BridgeHub", "dispatcher", contracts.Dispatcher.address],
      ["Hub", "L1BridgeHub", "registry", contracts.Registry.address],
      ["Hub", "L1BridgeHub", "vault", contracts.Vault.address],
      ["Dispatcher", "L1BridgeDispatcher", "localHub", contracts.Hub.address],
      ["Dispatcher", "L1BridgeDispatcher", "escrow", contracts.Escrow.address],
      ["Dispatcher", "L1BridgeDispatcher", "registry", contracts.Registry.address],
      ["Dispatcher", "L1BridgeDispatcher", "paused", false],
      ["Escrow", "L1BridgeEscrow", "registry", contracts.Registry.address],
      ["Vault", "L1OperationsVault", "owner", c.vaultOwner],
      ["Vault", "L1OperationsVault", "pendingOwner", zeroAddress],
      ["Hub", "L1BridgeHub", "escrow", contracts.Escrow.address],
      ["Hub", "L1BridgeHub", "settlement", c.settlement],
      ["Hub", "L1BridgeHub", "receiverCodeHash", c.receiverCodeHash],
      ["Dispatcher", "L1BridgeDispatcher", "outboxCodeHash", c.outboxCodeHash],
      ["Dispatcher", "L1BridgeDispatcher", "settlement", c.settlement],
      ["Dispatcher", "L1BridgeDispatcher", "factory", contracts.CallerFactory.address],
      ["CallerFactory", "GenericCallerFactory", "dispatcher", contracts.Dispatcher.address],
      ["Escrow", "L1BridgeEscrow", "hub", contracts.Hub.address],
      ["Escrow", "L1BridgeEscrow", "dispatcher", contracts.Dispatcher.address],
      ["Escrow", "L1BridgeEscrow", "metisToken", contracts.METIS.address],
      [
        "Registry",
        "L1AssetMappingRegistry",
        "assetDomain",
        keccak256(
          encodeAbiParameters(
            parseAbiParameters(
              "bytes32,bytes32,bytes32,address,address,address,address,address,address,address,address,address",
            ),
            [
              keccak256(stringToHex("METIS_ASSET_DOMAIN_V1")),
              c.genesisHash,
              c.network,
              contracts.Registry.address,
              contracts.Hub.address,
              contracts.Dispatcher.address,
              contracts.Escrow.address,
              addresses.L2AssetMappingRegistry,
              addresses.L2Outbox,
              addresses.L2BridgeDispatcher,
              addresses.L2NativeReserve,
              contracts.NativeTransfer.address,
            ],
          ),
        ),
      ],
      ["Registry", "L1AssetMappingRegistry", "metisToken", contracts.METIS.address],

      ["Hub", "L1BridgeHub", "feeVersion", 1],
      ["Hub", "L1BridgeHub", "paused", false],
      ["Hub", "L1BridgeHub", "baseFee", c.baseFee],
      ["Hub", "L1BridgeHub", "gasPrice", c.perGasFee],
      ["Hub", "L1BridgeHub", "assetFee", c.assetFee],
      ["Hub", "L1BridgeHub", "bytePrice", c.perByteFee],
      ["Hub", "L1BridgeHub", "maxTargetGas", c.maxTargetGas],
      ["Hub", "L1BridgeHub", "maxDataBytes", c.maxDataBytes],
      ["Dispatcher", "L1BridgeDispatcher", "epochCapacity", c.epochCapacity],
    ])
      await check(name, artifact, fn, expected);
    await check("Dispatcher", "L1BridgeDispatcher", "genericPrepared", false, [c.outboxDomain]);
    await check("Hub", "L1BridgeHub", "genericEnabled", false, [sourceDomain]);
    assert.deepEqual(await read("Hub", "L1BridgeHub", "checkpoint"), [
      zeroHash,
      0n,
      BigInt(c.epochCapacity),
    ]);
    if (c.legacy) {
      await check(
        "Registry",
        "LegacyL1AssetMappingRegistry",
        "approvedMappings",
        c.legacy.approvedMappings,
      );
      for (const { L1Token, L2Asset } of c.legacy.preservedTokens) {
        await check("Registry", "LegacyL1AssetMappingRegistry", "legacyUnderlying", L1Token, [
          L2Asset,
        ]);
        await check("Registry", "LegacyL1AssetMappingRegistry", "hasLegacyToken", true, [L1Token]);
      }
      for (const [i, token] of c.legacy.tokens.entries())
        await check("Escrow", "L1BridgeEscrow", "lockedERC20", c.legacy.amounts[i], [token]);
    }
  }
}

function forge(dir, stage, c, url, expected, options) {
  mkdirSync("contracts/cache/l1", { recursive: true });
  const scratch = mkdtempSync(resolve("contracts/cache/l1/stage-"));
  const output = join(scratch, "simulation.json");
  const cache = join(dir, "cache");
  mkdirSync(cache, { recursive: true, mode: 0o700 });
  const compilerCache = "solidity-files-cache.json";
  copyFileSync(join("contracts/cache", compilerCache), join(cache, compilerCache));
  try {
    const result = spawnSync(
      "forge",
      [
        "script",
        "script/DeployL1.s.sol:DeployL1",
        "--sig",
        stage + "()",
        "--rpc-url",
        url,
        "--sender",
        c.deployer,
        "--hardfork",
        "amsterdam",
        "--no-compile",
        "--cache-path",
        cache,
        "--no-storage-caching",
        "--offline",
        "--non-interactive",
        "--timeout",
        "240",
        ...options,
      ],
      {
        cwd: "contracts",
        stdio: ["inherit", 2, 2],
        env: {
          ...process.env,
          FOUNDRY_BROADCAST: join(dir, "broadcast"),
          METIS_L1_CONFIG: stringifyProtocolJSON(c),
          METIS_L1_EXPECTED: expected ? stringifyProtocolJSON(expected) : "",
          METIS_L1_SIMULATION: output,
        },
      },
    );
    if (result.error) throw result.error;
    assert.equal(result.status, 0, "Foundry " + stage + " failed");
    return existsSync(output) ? json(output) : undefined;
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
}

export async function run(
  action,
  dir,
  { stage, config, url, archiveUrl = url, signing = [], file } = {},
) {
  dir = resolve(dir);
  assert(url, "L1_RPC_URL required");
  // The bridge also exports its completed Settlement journal before planning or resuming.
  const archiveExport = action === "export" && archiveUrl !== url;
  const client = createPublicClient({ transport: http(archiveExport ? archiveUrl : url) });
  const planFile = join(dir, "plan.json");
  const plan = action === "plan" ? { stage, config: { ...config } } : json(planFile);
  const c = plan.config;
  requireGenesisForks(c);
  stage = plan.stage;
  assert(["settlement", "bridge"].includes(stage), "unknown stage");
  await network(client, c);
  if (stage === "settlement") {
    verifySettlementLayout(json("contracts/out/L1Settlement.sol/L1Settlement.json").storageLayout);
    const expected = settlementConfig(c);
    if (action === "plan") {
      if (!c.development) {
        assert.equal(
          c.proofConfigHash,
          expected.proofConfigHash,
          "independent proof configuration approval",
        );
        assert.equal(
          c.scheduleCommitment,
          expected.scheduleCommitment,
          "independent schedule prefix approval",
        );
      }
      Object.assign(c, expected);
    } else {
      for (const [name, value] of Object.entries(expected))
        assert.equal(c[name], value, name + " differs from plan");
      assert.equal(
        plan.genesisBindings.HistoryVersion,
        c.historyVersion,
        "Genesis history version",
      );
      assert.equal(
        plan.genesisBindings.HistoryInstance,
        c.historyInstance,
        "Genesis history instance",
      );
    }
    if (action !== "export") {
      if (!c.development)
        checkGuestHistory(c.guestHistory, c, expected.settlementProgramCommitment);
      if (c.upgradeVersions.length)
        checkPendingUpgrade(c, 0, (await client.getBlock()).timestamp, 0n);
    }
  }
  let previous = {};
  let earlier;
  if (stage === "bridge") {
    earlier = json(join(c.settlementDirectory, "plan.json"));
    assert.equal(earlier.stage, "settlement");
    if (!c.development)
      assert(
        !earlier.config.development && earlier.config.settlementProgram,
        "production bridge requires a bound production Settlement configuration",
      );
    const prior = await run("export", c.settlementDirectory, { url, archiveUrl });
    previous = prior.contracts;
    assert.equal(prior.network, c.network);

    assert.equal(addr(c.settlement), addr(prior.contracts.Settlement.address));
    assert.equal(c.outboxDomain, earlier.config.outboxDomain, "settlement Outbox domain");
    assert.deepEqual(
      c.anchor,
      earlier.config.anchor,
      "bridge Genesis differs from settlement anchor",
    );
    validateSchedule(c);
    checkScheduleExtension(earlier.config, c);
    if (c.approvedSettlementInstance) {
      assert.equal(
        c.approvedSettlementInstance,
        earlier.genesisBindings.SettlementInstance,
        "Genesis settlement instance",
      );
    }
    if (action !== "export")
      await state(client, earlier, previous, await client.getBlockNumber({ cacheTime: 0 }), {
        bridgeSchedule: c,
      });
  }
  if (["broadcast", "resume"].includes(action) && !c.development && c.genesisDirectory) {
    assert.deepEqual(
      parseProtocolJSON(stringifyProtocolJSON(genesisConfig(stage, c))),
      c,
      "Genesis configuration changed; regenerate plan",
    );
  }
  if (["broadcast", "resume"].includes(action) && c.candidateManifest) {
    const info = await client.request({ method: "anvil_nodeInfo" });
    assert(info.forkConfig?.forkUrl, "candidate manifests require a disposable Anvil fork");
  }
  if (action === "plan" || action === "broadcast") {
    assert.equal(
      await client.getTransactionCount({ address: c.deployer, blockTag: "pending" }),
      Number(c.nonce),
      "stale deployer nonce",
    );
    if (action === "plan") {
      mkdirSync(dir, { recursive: true });
      assert(!existsSync(planFile), "choose a new plan directory");
      plan.contracts = forge(dir, stage, c, url, undefined, []);
      if (stage === "settlement")
        assert.equal(
          addr(plan.contracts.HistoryRegistry.address),
          historyProxy(c),
          "predicted HistoryRegistry",
        );
      const binding = (name) => ({
        Account: plan.contracts[name].address,
        CodeHash: plan.contracts[name].codeHash,
      });
      plan.genesisBindings =
        stage === "settlement"
          ? {
              Settlement: binding("Settlement"),
              HistoryRegistry: binding("HistoryRegistry"),
              HistoryInstance: c.historyInstance,
              HistoryVersion: c.historyVersion,
              SettlementInstance: settlementInstance(c, plan.contracts.Settlement.address),
            }
          : {
              Hub: binding("Hub"),
              Receiver: binding("Dispatcher"),
              Escrow: binding("Escrow"),
              Registry: binding("Registry"),
              L1METISToken: plan.contracts.METIS.address,
            };
      for (const [name, binding] of Object.entries(c.approved ?? {})) {
        assert.equal(
          addr(plan.contracts[name].address),
          addr(binding.Account),
          name + " Genesis address",
        );
        assert.equal(plan.contracts[name].codeHash, binding.CodeHash, name + " Genesis code hash");
      }
      if (stage === "settlement" && addr(c.owner) !== addr(c.deployer)) {
        plan.ownerActions = [];
        for (const [name, accounts] of [
          ["setDAPublisher", c.publishers],
          ["setProver", c.provers],
        ]) {
          for (const account of accounts)
            plan.ownerActions.push({
              owner: c.owner,
              to: plan.contracts.Settlement.address,
              method: name,
              account,
              data: encodeFunctionData({
                abi: parseAbi([`function ${name}(address,bool)`]),
                functionName: name,
                args: [account, true],
              }),
            });
        }
      }
      if (c.approvedMETIS)
        assert.equal(
          addr(c.approvedMETIS),
          addr(plan.contracts.METIS.address),
          "Genesis METIS address",
        );
      if (stage === "settlement" && c.approvedSettlementInstance) {
        assert.equal(
          plan.genesisBindings.SettlementInstance,
          c.approvedSettlementInstance,
          "Genesis settlement instance",
        );
      }
      const dry = json(journal(dir, stage, c.chainId, true));
      plan.transactions = plannedTransactions(dry);
      save(planFile, plan);
      return plan;
    }
    assert(
      !existsSync(journal(dir, stage, c.chainId, false)),
      "existing broadcast; use resume or export",
    );
    forge(dir, stage, c, url, plan.contracts, []);
    assert.deepEqual(
      plannedTransactions(json(journal(dir, stage, c.chainId, true))),
      plan.transactions,
      "planned transaction inputs changed",
    );
    forge(dir, stage, c, url, plan.contracts, ["--broadcast", ...signing]);
  } else if (action === "resume") {
    const pending = json(journal(dir, stage, c.chainId, false));
    assert.deepEqual(
      plannedTransactions(pending),
      plan.transactions,
      "resume journal differs from plan",
    );
    for (const [name, contract] of Object.entries(plan.contracts)) {
      if (!contract.reused) continue;
      const code = await client.getCode({ address: contract.address });
      assert(code && keccak256(code) === contract.codeHash, name + " reused runtime changed");
    }
    forge(dir, stage, c, url, plan.contracts, ["--broadcast", "--resume", ...signing]);
  } else assert.equal(action, "export");
  const broadcast = json(file ?? journal(dir, stage, c.chainId, false));
  assert.equal(broadcast.transactions.length, plan.transactions.length, "incomplete broadcast");
  const contracts = structuredClone(plan.contracts);
  const receipts = new Map();
  let deploymentBlock = 0n;
  for (const [i, entry] of broadcast.transactions.entries()) {
    const hash = entry.hash;
    assert(
      hash && broadcast.receipts.some((r) => r.transactionHash === hash),
      "missing broadcast receipt",
    );
    // The archive may still be importing the block mined on the submission endpoint.
    const receipt = archiveExport
      ? await client.waitForTransactionReceipt({
          hash,
          checkReplacement: false,
          pollingInterval: 500,
          timeout: 15_000,
        })
      : await client.getTransactionReceipt({ hash });
    assert.equal(receipt.transactionHash, hash);
    assert.equal(receipt.status, "success", hash);
    if (receipt.blockNumber > deploymentBlock) deploymentBlock = receipt.blockNumber;
    const tx = await client.getTransaction({ hash });
    const t = plan.transactions[i];
    assert.equal(addr(tx.from), addr(t.from));
    assert.equal(tx.nonce, Number(t.nonce));
    assert.equal(tx.to?.toLowerCase() ?? null, t.to?.toLowerCase() ?? null);
    assert.equal(tx.value, BigInt(t.value));
    assert.equal(tx.input, t.input, "broadcast input differs from simulation");
    if (receipt.contractAddress)
      receipts.set(addr(receipt.contractAddress), { receipt, initCodeHash: keccak256(tx.input) });
    else if (
      stage === "bridge" &&
      tx.to &&
      addr(tx.to) === addr(contracts.DeterministicFactory.address)
    )
      receipts.set(addr(contracts.NativeTransfer.address), {
        receipt,
        initCodeHash: keccak256(slice(tx.input, 32)),
      });
  }
  for (const [name, item] of Object.entries(contracts)) {
    if (item.reused) continue;
    const deployment = receipts.get(addr(item.address));
    assert(deployment, name + " deployment receipt");
    const { receipt, initCodeHash } = deployment;
    Object.assign(item, {
      initCodeHash,
      transactionHash: receipt.transactionHash,
      blockNumber: receipt.blockNumber.toString(),
    });
  }
  const recordPath = join(dir, "addresses.json");
  const authorizationBlock = plan.ownerActions?.length
    ? existsSync(recordPath)
      ? BigInt(json(recordPath).authorizationBlock)
      : await client.getBlockNumber()
    : deploymentBlock;
  if (earlier) await state(client, earlier, previous, deploymentBlock, { bridgeSchedule: c });
  await state(client, plan, contracts, deploymentBlock, {
    verifyGrants: authorizationBlock === deploymentBlock,
  });
  if (authorizationBlock !== deploymentBlock)
    await state(client, plan, contracts, authorizationBlock);

  const record = {
    deploymentBlock: deploymentBlock.toString(),
    authorizationBlock: authorizationBlock.toString(),
    chainId: c.chainId,
    genesisHash: c.genesisHash,
    network: c.network,
    contracts: { ...previous, ...contracts },
  };
  save(recordPath, record);
  return record;
}

// Local callers may restart after any mined transaction or before writing their route files.
export async function deployLocal(stage, dir, config, { el0, el1 }, signing) {
  const rpc = { url: el0, archiveUrl: el1 };
  const planPath = join(dir, "plan.json");
  const plan = existsSync(planPath)
    ? json(planPath)
    : await run("plan", dir, { stage, config, ...rpc });
  assert.equal(plan.stage, stage);
  assert.deepEqual(
    parseProtocolJSON(stringifyProtocolJSON(plan.config)),
    parseProtocolJSON(
      stringifyProtocolJSON(preparedConfig(stage, { ...config, nonce: plan.config.nonce })),
    ),
    "local deployment configuration changed",
  );
  const path = journal(dir, stage, config.chainId, false);
  let action = "broadcast";
  if (existsSync(path)) {
    const log = json(path);
    action = log.receipts.length === plan.transactions.length ? "export" : "resume";
  }
  const record = await run(action, dir, { ...rpc, signing });
  return { plan, record };
}

async function checkRuntime(client, item, blockNumber) {
  const code = await client.getCode({ address: item.address, blockNumber });
  assert(code && keccak256(code) === item.codeHash, "unexpected upgrade dependency runtime");
}

// At one L1 block, check the independently approved Guest rules, program, adapter and
// actual pair. A new approval has no activation time, even for a future protocol version.
async function checkProofRoute(client, read, blockNumber, c, approval, action) {
  const { version, rangeVerifier, proofConfigHash, guestHistory, settlementProgram } = approval;
  assert.equal(approval.historyVersion, c.historyVersion, "wrong route history version");
  const derived = proofProfile({ ...c, settlementProgram }, version);
  assert.equal(derived.proofConfigHash, proofConfigHash, "proof configuration approval");
  checkGuestHistory(guestHistory, c, derived.settlementProgramCommitment);
  if (action !== "plan-proof") {
    const installed = await read("proofConfigs", [proofConfigHash]);
    assert.deepEqual(
      installed.slice(0, 3),
      [addr(rangeVerifier.address), version, c.historyVersion],
      "unapproved proof route",
    );
    // Historical activation checks use the retained entry. A later disable
    // only affects live route checks and new submissions.
    if (action === "verify-upgrade") return derived.settlementProgramCommitment;
    assert(installed[3], "disabled proof route");
  }
  await checkRuntime(client, rangeVerifier, blockNumber);
  const adapter = await client.readContract({
    address: rangeVerifier.address,
    blockNumber,
    abi: parseAbi(["function proofConfigHash() view returns (bytes32)"]),
    functionName: "proofConfigHash",
  });
  assert.equal(adapter, proofConfigHash, "verifier configuration");
  return derived.settlementProgramCommitment;
}

async function governanceCall(client, call, account, result) {
  await client.simulateContract({ ...call, account, blockNumber: result.blockNumber });
  return { ...result, from: account, to: call.address, data: encodeFunctionData(call) };
}

// Registry upgrades use its existing protected ProxyAdmin. A delayed batch can use
// a newer checkpoint under an older Metis protocol. Only end times strictly below
// the Accepted watermark are excluded. Retain all earlier proof routes.
async function historyAction(client, read, blockNumber, c, registry, approval, current, verify) {
  const { historyImplementation, historyRoutes, upgradeOwner } = approval;
  const count = Number(await read("upgradeCount"));
  await checkInstalledPrefix(read, c, count);
  const historyVersion = c.historyVersion;
  assert(
    verify ? current === historyVersion : current < historyVersion,
    "unexpected history upgrade position",
  );
  const first = await read("versionAt", [await read("latestAcceptedExecutionTime")]);
  // Settlement can advance during governance finality. A reviewed prefix
  // may have retired, but the entire outstanding suffix must still be live.
  const start = c.initialProtocolVersion + count + 1 - historyRoutes.length;
  assert(
    start >= c.initialProtocolVersion && (verify ? start <= first : start === first),
    "incomplete history proof routes",
  );
  for (const [i, route] of historyRoutes.entries()) {
    assert.equal(route.version, start + i, "wrong history protocol version");
    if (route.version < first) continue;
    await checkProofRoute(client, read, blockNumber, c, route, "verify-proof");
  }
  const slot = async (key) =>
    addr(
      "0x" +
        (
          await client.getStorageAt({
            address: registry.address,
            slot: key,
            blockNumber,
          })
        ).slice(-40),
    );
  const admin = await slot(adminSlot);
  assert.equal(admin, addr(registry.admin), "Registry ProxyAdmin");
  const abi = json("contracts/out/ProxyAdmin.sol/ProxyAdmin.default.json").abi;
  const owner = await client.readContract({
    address: admin,
    abi,
    blockNumber,
    functionName: "owner",
  });
  assert.equal(addr(upgradeOwner), owner, "Registry upgrade owner");
  assert.notEqual(owner, await read("owner"), "Registry upgrade owner must be independent");
  const result = { historyVersion, blockNumber, implementation: historyImplementation.address };
  if (verify) {
    assert.equal(
      await slot(implementationSlot),
      addr(historyImplementation.address),
      "Registry implementation",
    );
    return result;
  }
  const call = {
    address: admin,
    abi,
    functionName: "upgradeAndCall",
    args: [registry.address, historyImplementation.address, "0x"],
  };
  return governanceCall(client, call, upgradeOwner, result);
}

// These commands only simulate and verify governance calls. The protected owner sends
// each approved transaction separately. Never mutate a historical deployment record.
export async function upgradeAction(client, dir, c, approval, action) {
  await network(client, c);
  const plan = json(join(dir, "plan.json"));
  requireGenesisForks(plan.config);
  assert.equal(plan.stage, "settlement");
  const deployment = json(join(dir, "addresses.json"));
  const { Settlement, HistoryRegistry, HistoryRegistryImplementation } = deployment.contracts;
  assert.equal(deployment.network, c.network, "unexpected network");
  for (const [name, binding] of Object.entries(c.approved ?? {})) {
    const proxy = deployment.contracts[name];
    assert.equal(addr(proxy.address), addr(binding.Account), name + " Genesis address");
    assert.equal(proxy.codeHash, binding.CodeHash, name + " Genesis runtime");
  }
  assert.equal(deployment.genesisHash, c.genesisHash, "unexpected L1 genesis");
  assert.equal(addr(HistoryRegistry.address), historyProxy(c), "predicted HistoryRegistry");
  const blockNumber = await client.getBlockNumber({ cacheTime: 0 });
  const target = {
    address: Settlement.address,
    abi: json("contracts/out/L1Settlement.sol/L1Settlement.json").abi,
  };
  const read = (functionName, args = []) =>
    client.readContract({ ...target, functionName, args, blockNumber });
  for (const item of [Settlement, HistoryRegistry]) await checkRuntime(client, item, blockNumber);
  assert.equal(await read("network"), c.network);
  const instance = settlementInstance(c, target.address);
  if (c.approvedSettlementInstance)
    assert.equal(c.approvedSettlementInstance, instance, "Genesis settlement instance");
  assert.equal(await read("settlementInstance"), instance);
  assert.equal(addr(await read("historyRegistry")), addr(HistoryRegistry.address));
  assert.equal(await read("initialProtocolVersion"), c.initialProtocolVersion);
  assert.equal(await read("development"), false, "production verifier required");
  validateSchedule(c);
  checkScheduleExtension(plan.config, c);

  // A disabled program may no longer be available. Read the retained configuration
  // directly and never depend on a call to the adapter in order to stop using it.
  if (action === "plan-disable" || action === "verify-disable") {
    const { proofConfigHash, upgradeOwner } = approval;
    const [verifier, version, historyVersion, enabled] = await read("proofConfigs", [
      proofConfigHash,
    ]);
    assert.notEqual(verifier, zeroAddress, "unknown proof configuration");
    const result = { proofConfigHash, verifier, version, historyVersion, enabled, blockNumber };
    if (action === "verify-disable") {
      assert.equal(enabled, false, "proof configuration still enabled");
      return result;
    }
    const call = { ...target, functionName: "disableProofConfig", args: [proofConfigHash] };
    return governanceCall(client, call, upgradeOwner, result);
  }

  const {
    version,
    historyVersion,
    rangeVerifier,
    proofConfigHash,
    scheduleCommitment,
    upgradeOwner,
  } = approval;
  const current = await client.readContract({
    address: HistoryRegistry.address,
    blockNumber,
    abi: json("contracts/out/HistoryRegistry.sol/HistoryRegistry.json").abi,
    functionName: "historyVersion",
  });
  // Check a candidate directly before activation, and use the archived implementation
  // when verifying an old route. The current implementation cannot describe an old proof.
  const initial = historyVersion === plan.config.historyVersion;
  const implementation = initial ? HistoryRegistryImplementation : approval.historyImplementation;
  assert(implementation, "approved Registry implementation required");
  requireGenesisForks(implementation);
  const rules = initial
    ? c
    : {
        ...c,
        historyVersion,
        slotsPerEpoch: implementation.slotsPerEpoch,
      };
  await checkRuntime(client, implementation, blockNumber);
  await checkHistoryRegistry(client, implementation.address, blockNumber, rules);
  // A third version may now be active. Its identity must still match even
  // when neither the initial release nor this approval describes its rules.
  const liveRules =
    current === historyVersion ? rules : current === plan.config.historyVersion ? c : null;
  await checkHistoryRegistry(client, HistoryRegistry.address, blockNumber, c, liveRules);
  const verify = action.startsWith("verify-");
  if (action === "plan-history" || action === "verify-history") {
    assert(!initial, "initial history version belongs to deployment");
    return historyAction(
      client,
      read,
      blockNumber,
      rules,
      HistoryRegistry,
      approval,
      current,
      verify,
    );
  }

  const result = { version, historyVersion, blockNumber, proofConfigHash };
  const program = await checkProofRoute(client, read, blockNumber, rules, approval, action);
  if (action === "verify-proof") return result;
  if (action === "plan-proof") {
    const args = [
      version,
      historyVersion,
      { verifier: rangeVerifier.address, configHash: proofConfigHash },
      program,
    ];
    return governanceCall(
      client,
      { ...target, functionName: "approveProofConfig", args },
      upgradeOwner,
      result,
    );
  }
  assert(action === "plan-upgrade" || action === "verify-upgrade", "unknown governance action");
  assert.equal(
    settlementConfig(rules, version).scheduleCommitment,
    scheduleCommitment,
    "schedule prefix approval",
  );
  const offset = version - c.initialProtocolVersion - 1;
  const count = Number(await read("upgradeCount"));
  assert(
    offset >= 0 && (verify ? count > offset : count === offset),
    "unexpected upgrade position",
  );
  await checkInstalledPrefix(read, c, Math.min(count, offset + 1));
  if (verify) {
    assert.equal(await read("scheduleCommitments", [version]), scheduleCommitment);
    return { ...result, scheduleCommitment };
  }
  assert.equal(historyVersion, current, "activation requires current history version");
  const timestamp = BigInt(c.upgradeTimestamps[offset]);
  const call = {
    ...target,
    functionName: "appendUpgrade",
    args: [{ timestamp, version }, proofConfigHash],
  };
  return governanceCall(client, call, upgradeOwner, { ...result, timestamp, scheduleCommitment });
}

if (process.argv[1] && pathToFileURL(resolve(process.argv[1])).href === import.meta.url) {
  const [action, ...args] = process.argv.slice(2);
  const [stage, configFile, dir] = args;
  const options = { url: process.env.L1_RPC_URL };
  if (/^(plan|verify)-(proof|disable|upgrade|history)$/.test(action)) {
    const approval = json(configFile);
    const c = genesisConfig("settlement", approval);
    const client = createPublicClient({ transport: http(options.url) });
    console.log(stringifyProtocolJSON(await upgradeAction(client, stage, c, approval, action)));
  } else if (action === "derive" || action === "derive-proof") {
    const settings = json(args[0]);
    const c = genesisConfig("settlement", settings);
    if (settings.historyVersion !== undefined) c.historyVersion = settings.historyVersion;
    console.log(
      stringifyProtocolJSON(
        action === "derive-proof" ? proofProfile(c, c.version) : deriveSettlement(c, c.version),
      ),
    );
  } else {
    if (action === "plan") {
      options.stage = stage;
      const settings = json(configFile);
      options.config = genesisConfig(stage, settings);
    } else if (action === "export") options.file = args[1];
    else options.signing = args.slice(1);
    await run(action, action === "plan" ? dir : args[0], options);
  }
}
