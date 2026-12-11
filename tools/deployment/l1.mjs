// Run from the repository root. Each directory owns one stage and its Foundry journal.
import { bridgeSourceDomain } from "@metisl2/sdk/bridge";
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
import { implementationSlot } from "../da/accepted-layout.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "../da/protocol-json.mjs";

const json = (path) => parseProtocolJSON(readFileSync(path));
const addr = (value) => getAddress(value.toLowerCase());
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

const genesisProofConfig = keccak256(stringToHex("metis_genesis_proof_config"));
const proofConfigKeys = [
  "aggregationVkey",
  "rangeVkeyCommitment",
  "daVkeyCommitment",
  "signatureVkeyCommitment",
  "rollupConfigHash",
];

// The production profile commits to the genesis proof configuration and the Ziren verifier's key hash. A proof
// configuration approved later does not change it.
export function productionProfile(c, history, verifierHash) {
  const config = proofConfigKeys.map((key) => c.proofConfig?.[key]);
  assert(
    config.every((id) => id && id !== zeroHash) && verifierHash && verifierHash !== zeroHash,
    "incomplete proof configuration",
  );
  const [aggregationVkey, ...children] = config;
  const commitment = keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,bytes32,bytes32,bytes32,bytes32"), [
      domain("METIS_SETTLEMENT_PROGRAM_V1"),
      aggregationVkey,
      keccak256(
        encodeAbiParameters(parseAbiParameters("bytes32,bytes32,bytes32,bytes32,bytes32"), [
          domain("METIS_ZIREN_CHILD_PROGRAMS_V1"),
          ...children,
        ]),
      ),
      verifierHash,
      domain("METIS_ZIREN_SETTLEMENT_PROOF_VALUES_V1"),
    ]),
  );
  const schedule = keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,(uint64,bytes32)[]"), [
      domain("METIS_SOURCE_PROFILE_SCHEDULE_V1"),
      c.profiles.map((profile, i) => [BigInt(c.profileStarts[i]), profile]),
    ]),
  );
  const profile = keccak256(
    encodeAbiParameters(
      parseAbiParameters(
        "bytes32,bytes32,bytes32,uint32,bytes32,bytes32,address,bytes32,bytes32,bytes32,uint64,uint64,bytes32,bytes32",
      ),
      [
        domain("METIS_SETTLEMENT_PROFILE_CONFIG_V1"),
        c.network,
        schedule,
        1, // Shipped Blob codec.
        domain("METIS_KZG_BINDING_V1"),
        blobRootDomain,
        history,
        c.genesisHash,
        c.historyInstance,
        c.historyProfile,
        BigInt(c.gloasEpoch),
        BigInt(c.slotsPerEpoch),
        commitment,
        domain("METIS_SETTLEMENT_PUBLIC_VALUES_V1"),
      ],
    ),
  );
  return { profile, commitment };
}

const proxies = {
  Settlement: "L1Settlement",
  Hub: "L1BridgeHub",
  Dispatcher: "L1BridgeDispatcher",
  Escrow: "L1BridgeEscrow",
  Registry: "AssetMappingRegistry",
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

async function state(client, plan, contracts, blockNumber, verifyGrants = true) {
  const { config: c, stage, genesisBindings } = plan;
  const read = (name, artifact, fn, args = []) =>
    client.readContract({
      blockNumber,
      address: contracts[name].address,
      abi: json(
        `contracts/out/${artifact === "ERC20Adapter" ? "AssetMappingRegistry" : artifact}.sol/${artifact}.json`,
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
    const admin = await slot(adminSlot);
    // Without an admin nothing can upgrade the proxy, nor approve a proof configuration of the settlement.
    assert.notEqual(admin, zeroAddress, name + " proxy admin");
    const owner = await client.readContract({
      blockNumber,
      address: admin,
      abi: parseAbi(["function owner() view returns(address)"]),
      functionName: "owner",
    });
    equal(implementation, contracts[name + "Implementation"].address, name + " implementation");
    equal(owner, c.upgradeOwner, name + " upgrade owner");
    if (name !== "Escrow") {
      equal(await read(name, proxies[name], "owner"), c.owner, name + " business owner");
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
    for (const [fn, expected] of Object.entries({
      network: c.genesisHash,
      instance: c.historyInstance,
      historyProfile: c.historyProfile,
      gloasEpoch: c.gloasEpoch,
      slotsPerEpoch: c.slotsPerEpoch,
    }))
      await check("HistoryRegistry", "HistoryRegistry", fn, expected);
    for (const [fn, expected] of Object.entries({
      settlementInstance: genesisBindings.SettlementInstance,
      network: c.network,
      settlementProfile: c.settlementProfile,
      historyRegistry: contracts.HistoryRegistry.address,
      rangeVerifier: contracts.RangeVerifier.address,
      outboxDomain: c.outboxDomain,
      successorOutboxDomain: c.successorOutboxDomain,
      outboxActivationE: c.outboxActivationE,
      // One proof configuration is approved at initialization.
      currentProofConfig: genesisProofConfig,
      previousProofConfig: zeroHash,
    }))
      await check("Settlement", "L1Settlement", fn, expected);
    await check("Settlement", "L1Settlement", "genesisAnchor", c.anchor);
    // A development deployment gets placeholder program keys from the script.
    if (!c.development) {
      const approved = await read("Settlement", "L1Settlement", "proofConfigs", [
        genesisProofConfig,
      ]);
      for (const key of proofConfigKeys)
        equal(approved[key], c.proofConfig[key], "Settlement.proofConfigs." + key);
    }
    for (let i = 0; i < c.profiles.length; i++)
      await check(
        "Settlement",
        "L1Settlement",
        "sourceProfiles",
        [c.profileStarts[i], c.profiles[i]],
        [BigInt(i)],
      );
    await check(
      "AcceptedFinality",
      "L1AcceptedFinalityVerifier",
      "settlement",
      contracts.Settlement.address,
    );
    await check(
      "AcceptedFinality",
      "L1AcceptedFinalityVerifier",
      "verifier",
      contracts.FinalityVerifier.address,
    );
    if (!c.development) {
      const verifierHash = await client.readContract({
        blockNumber,
        address: contracts.RangeVerifier.address,
        abi: parseAbi(["function VERIFIER_HASH() view returns (bytes32)"]),
        functionName: "VERIFIER_HASH",
      });
      const { profile, commitment } = productionProfile(
        c,
        contracts.HistoryRegistry.address,
        verifierHash,
      );
      equal(c.settlementProfile, profile, "configured production profile");
      await check("Settlement", "L1Settlement", "settlementProgram", commitment);
      const finalityProfile = await client.readContract({
        blockNumber,
        address: contracts.FinalityVerifier.address,
        abi: parseAbi(["function profileID() view returns (bytes32)"]),
        functionName: "profileID",
      });
      equal(finalityProfile, profile, "FinalityVerifier profile");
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
    const addresses = json("genesis/profile.json").SystemAddresses;
    const sourceDomain = bridgeSourceDomain({
      sourceChainId: BigInt(c.chainId),
      sourceNetworkInstanceId: c.genesisHash,
      targetChainId: BigInt(c.l2ChainId),
      targetNetworkInstanceId: c.network,
      outboxInstanceId: c.l1OutboxInstance,
      messageVersion: 1,
      commitmentVersion: 1,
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
      ["Dispatcher", "L1BridgeDispatcher", "outbox", addresses.L2Outbox],
      ["Dispatcher", "L1BridgeDispatcher", "genesisExecutionHeight", c.genesisHeight],
      ["Hub", "L1BridgeHub", "sendEnabled", false],
      ["Hub", "L1BridgeHub", "escrow", contracts.Escrow.address],
      ["Hub", "L1BridgeHub", "finality", c.finality],
      ["Hub", "L1BridgeHub", "receiverCodeHash", c.receiverCodeHash],
      ["Dispatcher", "L1BridgeDispatcher", "outboxCodeHash", c.outboxCodeHash],
      ["Dispatcher", "L1BridgeDispatcher", "finality", c.finality],
      ["Dispatcher", "L1BridgeDispatcher", "callerFactory", contracts.CallerFactory.address],
      ["CallerFactory", "GenericCallerFactory", "dispatcher", contracts.Dispatcher.address],
      ["Escrow", "L1BridgeEscrow", "hub", contracts.Hub.address],
      ["Escrow", "L1BridgeEscrow", "dispatcher", contracts.Dispatcher.address],
      ["Escrow", "L1BridgeEscrow", "metisToken", contracts.METIS.address],
      ["Registry", "AssetMappingRegistry", "source", contracts.Hub.address],
      ["Registry", "AssetMappingRegistry", "dispatcher", contracts.Dispatcher.address],
      ["Registry", "AssetMappingRegistry", "metisToken", contracts.METIS.address],
      ["ERC20Adapter", "ERC20Adapter", "registry", contracts.Registry.address],
      ["Hub", "L1BridgeHub", "baseFee", c.baseFee],
      ["Hub", "L1BridgeHub", "gasPrice", c.perGasFee],
      ["Hub", "L1BridgeHub", "bytePrice", c.perByteFee],
      ["Hub", "L1BridgeHub", "maxTargetGas", c.maxTargetGas],
      ["Hub", "L1BridgeHub", "maxDataBytes", c.maxDataBytes],
      ["Dispatcher", "L1BridgeDispatcher", "epochCapacity", c.epochCapacity],
    ])
      await check(name, artifact, fn, expected);
    for (const domain of [c.outboxDomain, c.successorOutboxDomain].filter((d) => BigInt(d) !== 0n))
      await check("Dispatcher", "L1BridgeDispatcher", "receivePrepared", false, [domain]);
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
        c.hardfork,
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

export async function run(action, dir, { stage, config, url, signing = [], file } = {}) {
  dir = resolve(dir);
  assert(url, "L1_RPC_URL required");
  const client = createPublicClient({ transport: http(url) });
  const planFile = join(dir, "plan.json");
  const plan = action === "plan" ? { stage, config } : json(planFile);
  const c = plan.config;
  stage = plan.stage;
  assert(["settlement", "bridge"].includes(stage), "unknown stage");
  await network(client, c);
  if (stage === "settlement" && !c.development)
    assert(c.proofConfig, "production proof configuration required");
  let previous = {};
  if (stage === "bridge") {
    const earlier = json(join(c.settlementDirectory, "plan.json"));
    assert.equal(earlier.stage, "settlement");
    if (!c.development)
      assert(
        !earlier.config.development && earlier.config.proofConfig,
        "production bridge requires a bound production Settlement Profile",
      );
    const prior = await run("export", c.settlementDirectory, { url });
    previous = prior.contracts;
    assert.equal(prior.network, c.network);

    if (action !== "export") await state(client, earlier, prior.contracts);
    assert.equal(addr(c.finality), addr(prior.contracts.AcceptedFinality.address));
    assert.equal(c.outboxDomain, earlier.config.outboxDomain);
    assert.equal(c.successorOutboxDomain, earlier.config.successorOutboxDomain);
    assert.deepEqual(
      c.anchor,
      earlier.config.anchor,
      "bridge Genesis differs from settlement anchor",
    );
    assert.deepEqual(c.profiles, earlier.config.profiles, "settlement source profiles");
    assert.deepEqual(
      c.profileStarts.map(BigInt),
      earlier.config.profileStarts.map(BigInt),
      "settlement source profile schedule",
    );
    assert.equal(
      BigInt(c.outboxActivationE),
      BigInt(earlier.config.outboxActivationE),
      "settlement activation height",
    );
    if (c.approvedSettlementInstance) {
      assert.equal(
        c.approvedSettlementInstance,
        earlier.genesisBindings.SettlementInstance,
        "Genesis settlement instance",
      );
      assert.equal(
        c.approvedSettlementProfile,
        earlier.config.settlementProfile,
        "Genesis settlement profile",
      );
    }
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
      const binding = (name) => ({
        Account: plan.contracts[name].address,
        CodeHash: plan.contracts[name].codeHash,
      });
      const proxy = (name) => ({
        Proxy: binding(name),
        Implementation: binding(name + "Implementation"),
      });
      plan.genesisBindings =
        stage === "settlement"
          ? {
              Settlement: proxy("Settlement"),
              SettlementInstance: settlementInstance(c, plan.contracts.Settlement.address),
              SettlementProfile: c.settlementProfile,
            }
          : {
              Hub: proxy("Hub"),
              Receiver: proxy("Dispatcher"),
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
        assert.equal(
          c.settlementProfile,
          c.approvedSettlementProfile,
          "Genesis settlement profile",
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
    const receipt = await client.getTransactionReceipt({ hash });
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
  await state(client, plan, contracts, deploymentBlock, authorizationBlock === deploymentBlock);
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
export async function deployLocal(stage, dir, config, url, signing) {
  const planPath = join(dir, "plan.json");
  const plan = existsSync(planPath)
    ? json(planPath)
    : await run("plan", dir, { stage, config, url });
  assert.equal(plan.stage, stage);
  assert.deepEqual(
    parseProtocolJSON(stringifyProtocolJSON(plan.config)),
    parseProtocolJSON(stringifyProtocolJSON({ ...config, nonce: plan.config.nonce })),
    "local deployment configuration changed",
  );
  const path = journal(dir, stage, config.chainId, false);
  let action = "broadcast";
  if (existsSync(path)) {
    const log = json(path);
    action = log.receipts.length === plan.transactions.length ? "export" : "resume";
  }
  const record = await run(action, dir, { url, signing });
  return { plan, record };
}

if (process.argv[1] && pathToFileURL(resolve(process.argv[1])).href === import.meta.url) {
  const [action, ...args] = process.argv.slice(2);
  const [stage, configFile, dir] = args;
  const options = { url: process.env.L1_RPC_URL };
  if (action === "plan") {
    options.stage = stage;
    const settings = json(configFile);
    options.config = genesisConfig(stage, settings);
  } else if (action === "export") options.file = args[1];
  else options.signing = args.slice(1);
  await run(action, action === "plan" ? dir : args[0], options);
}
