import { checkpointRecoveryCommand } from "../go-command.mjs";
import { nativeAccepted } from "../da/native.mjs";
import { verifyRangeHistory } from "../da/range-history.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "../da/protocol-json.mjs";
import {
  historyCheckpointID,
  checkHistoryCheckpoint,
  historyRules,
  checkpointRuleFlags,
} from "./checkpoint.mjs";
import {
  discoverAcceptedDemands,
  collectAcceptedDemands,
  verifyDemandResult,
  readTask,
  saveTask,
  reconcileRegistration,
  registrationStatus,
  registrationBacklog,
  beaconRootWindowSlots,
} from "./registration-task.mjs";
import { historicalBoundary } from "../l1/preset.mjs";
import assert from "node:assert/strict";
import { mkdirSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import {
  createPublicClient,
  createWalletClient,
  encodeFunctionData,
  decodeEventLog,
  defineChain,
  encodeAbiParameters,
  http,
  keccak256,
  parseTransaction,
  parseAbiParameters,
  stringToHex,
} from "viem";
import { mnemonicToAccount, privateKeyToAccount } from "viem/accounts";

const [work, mode] = process.argv.slice(2);
const follow = mode === "follow";
const audit = mode === "audit";
const consume = mode === "consume-accepted";
const settlementRun =
  audit || follow || consume || mode === "settlement-first" || mode === "settlement-next";
const resume = mode === "recover-window";
if (mode !== undefined && !settlementRun && !resume && mode !== "capture-window") {
  throw new Error("unsupported checkpoint mode: " + mode);
}
const route = settlementRun && JSON.parse(readFileSync(join(work, "route.json")));
const directory = join(work, "window");

const json = (name) => parseProtocolJSON(readFileSync(join(directory, name + ".json")));
const save = (name, value) =>
  writeFileSync(join(directory, name + ".json"), stringifyProtocolJSON(value) + "\n");
const { bn0, el0, bn1, el1 } = JSON.parse(
  readFileSync(
    (settlementRun && process.env.METIS_L1_SOURCES) || join(work, "sources.json"),
    "utf8",
  ),
);
const artifact = JSON.parse(
  readFileSync("contracts/out/HistoryRegistry.sol/HistoryRegistry.json", "utf8"),
);
const chain = defineChain({
  id: 754157,
  name: "checkpoint-devnet",
  nativeCurrency: { name: "ETH", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [el0] } },
});
const reader = createPublicClient({ chain, transport: http(el0) });
assert.equal(
  await reader.getChainId(),
  chain.id,
  "registration requires the local development chain",
);
const account = audit
  ? undefined
  : settlementRun
    ? privateKeyToAccount(readFileSync(join(work, "registrar.key"), "utf8").trim())
    : mnemonicToAccount("test test test test test test test test test test test junk");
if (settlementRun && !audit)
  assert.equal(account.address, route.registrar, "incorrect registration account");
const wallet = createWalletClient({ account, chain, transport: http(el0) });
const network = (await reader.getBlock({ blockNumber: 0n })).hash;
if (settlementRun) assert.equal(network, route.genesisHash, "wrong Ethereum genesis");
const instance = settlementRun
  ? route.historyInstance
  : keccak256(stringToHex("Metis.HistoryRegistry.Devnet"));
const replica = el1 && createPublicClient({ chain, transport: http(el1) });
async function receipt(hash) {
  try {
    return await reader.getTransactionReceipt({ hash });
  } catch (error) {
    if (
      error.name === "TransactionReceiptNotFoundError" ||
      error.message.includes("transaction indexing is in progress")
    )
      return null;
    throw error;
  }
}
async function mined(hash) {
  // Either independent EL can supply the next payload during Beacon failover.
  if (mode && replica && el0 !== el1) {
    const raw = await reader.request({ method: "eth_getRawTransactionByHash", params: [hash] });
    try {
      assert.equal(await replica.sendRawTransaction({ serializedTransaction: raw }), hash);
    } catch (error) {
      const known = await replica.getTransaction({ hash });
      if (known.hash !== hash) throw error;
    }
  }
  const deadline = Date.now() + 240000;
  while (Date.now() < deadline) {
    const included = await receipt(hash);
    if (included) {
      assert.equal(included.status, "success");
      return included;
    }
    await delay(1000);
  }
  throw Error("timed out waiting for " + hash);
}
const { data: spec } = await (await fetch(bn0 + "/eth/v1/config/spec")).json();
assert.equal(spec.PRESET_BASE, "minimal", "local checkpoint registration requires minimal");
assert.equal(spec.GLOAS_FORK_EPOCH, "0", "Gloas genesis required");
const windowSlots = Number(spec.SLOTS_PER_HISTORICAL_ROOT);
mkdirSync(directory, { recursive: true });
const deploymentPath = join(directory, "registry-" + network + ".json");
const knownAddress = settlementRun
  ? route.registry
  : resume
    ? json("baseline").registry
    : readTask(deploymentPath)?.address;
let address = knownAddress;
if (!address) {
  const proxy = JSON.parse(
    readFileSync(
      "contracts/out/TransparentUpgradeableProxy.sol/TransparentUpgradeableProxy.default.json",
    ),
  );
  const implementation = (
    await mined(
      await wallet.deployContract({
        abi: artifact.abi,
        bytecode: artifact.bytecode.object,
        args: [network, instance, BigInt(spec.SLOTS_PER_EPOCH), 1],
      }),
    )
  ).contractAddress;
  const admin = mnemonicToAccount("test test test test test test test test test test test junk", {
    addressIndex: 2,
  }).address;
  address = (
    await mined(
      await wallet.deployContract({
        abi: proxy.abi,
        bytecode: proxy.bytecode.object,
        args: [
          implementation,
          admin,
          encodeFunctionData({ abi: artifact.abi, functionName: "historyVersion" }),
        ],
      }),
    )
  ).contractAddress;
  saveTask(deploymentPath, { address, implementation });
}
const contract = { address, abi: artifact.abi };
// The standalone EIP-4788 exercise creates its own chain without a Metis
// Genesis package. Settlement and recovery use their approved authority file.
const auth = mode
  ? parseProtocolJSON(readFileSync(join(work, "source/authority.json")))
  : { genesis: network, preset: spec.PRESET_BASE };
const [historyVersion, registryNetwork, registryInstance, slotsPerEpoch] = await Promise.all(
  ["historyVersion", "network", "instance", "slotsPerEpoch"].map((functionName) =>
    reader.readContract({ ...contract, functionName }),
  ),
);
assert.equal(registryNetwork, network, "Registry Ethereum genesis");
assert.equal(registryInstance, instance, "Registry instance");
assert.equal(slotsPerEpoch, BigInt(spec.SLOTS_PER_EPOCH), "Beacon preset");
const approved = route || { genesisHash: network, historyInstance: instance };
const currentRules = historyRules(auth, network, historyVersion);
assert.equal(slotsPerEpoch, BigInt(currentRules.slotsPerEpoch), "approved Registry preset");
async function isRegistered(id, expectedVersion, client = reader) {
  const version = await client.readContract({
    ...contract,
    functionName: "checkpointVersions",
    args: [id],
  });
  if (!version) return false;
  assert.equal(version, expectedVersion, "registered History version mismatch");
  return true;
}
// Preserve uint64 values exactly across a saved task and its first in-memory use.
const exactInteger = (n) => (n <= Number.MAX_SAFE_INTEGER ? Number(n) : n);
function registeredCheckpoint({ epoch, slot, blockRoot, stateRoot, id, historyVersion: version }) {
  const registration = {
    Network: network,
    Instance: instance,
    HistoryVersion: version,
    Epoch: exactInteger(epoch),
    Slot: exactInteger(slot),
    BlockRoot: blockRoot,
    StateRoot: stateRoot,
  };
  const checkpoint = { id: id ?? historyCheckpointID(registration), registration };
  checkHistoryCheckpoint(checkpoint, approved, auth);
  return checkpoint;
}

function header(h) {
  return {
    slot: BigInt(h.slot),
    proposerIndex: BigInt(h.proposer_index),
    parentRoot: h.parent_root,
    stateRoot: h.state_root,
    bodyRoot: h.body_root,
  };
}

const genesis = await (await fetch(bn0 + "/eth/v1/beacon/genesis")).json();
const genesisTime = BigInt(genesis.data.genesis_time),
  slotSeconds = BigInt(spec.SECONDS_PER_SLOT);
async function register(minSlot = 1n, demand) {
  const path = join(
    directory,
    `registration-${network}-${address}-${minSlot}${demand ? "-" + demand.batchCommitment : ""}.json`,
  );
  const reconcile = (task) =>
    reconcileRegistration(task, {
      registered: (id) => isRegistered(id, task.checkpoint.registration.HistoryVersion),
      receipt,
      nonce: () => reader.getTransactionCount({ address: account.address, blockTag: "latest" }),
      replace: async () => {
        const tx = parseTransaction(task.raw);
        const latest = await reader.getBlock();
        return (
          tx.maxFeePerGas < latest.baseFeePerGas ||
          (task.observedAt &&
            latest.timestamp >= BigInt(task.observedAt) + beaconRootWindowSlots * slotSeconds)
        );
      },
      publish: async (raw, hash) => {
        for (const client of replica && el1 !== el0 ? [reader, replica] : [reader]) {
          try {
            assert.equal(await client.sendRawTransaction({ serializedTransaction: raw }), hash);
          } catch (error) {
            if ((await client.getTransaction({ hash })).hash !== hash) throw error;
          }
        }
      },
      wait: async (hash) => {
        try {
          return await reader.waitForTransactionReceipt({
            hash,
            pollingInterval: 500,
            timeout: 240000,
          });
        } catch (error) {
          if (follow && error.name === "WaitForTransactionReceiptTimeoutError") return null;
          throw error;
        }
      },
    });
  let previous = readTask(path);
  if (previous) {
    checkHistoryCheckpoint(previous.checkpoint, approved, auth);
    const completed = await reconcile(previous);
    if (completed) {
      if (demand) await verifyRangeHistory(work, demand.name, demand.facts, completed);
      return completed;
    }
  }
  if (settlementRun) {
    const events = await reader.getContractEvents({
      ...contract,
      eventName: "CheckpointRegistered",
      fromBlock: BigInt(route.fromBlock),
      toBlock: "latest",
      strict: true,
    });
    for (const { args } of events) {
      if (args.slot < minSlot) continue;
      const checkpoint = registeredCheckpoint(args);
      if (!(await isRegistered(args.id, args.historyVersion))) continue;
      try {
        if (demand) await verifyRangeHistory(work, demand.name, demand.facts, checkpoint);
      } catch (error) {
        console.error(
          "Registered checkpoint cannot open requested facts:",
          checkpoint.id,
          error.message,
        );
        continue;
      }
      saveTask(path, { checkpoint });
      return checkpoint;
    }
  }
  const deadline = Date.now() + 900000;
  while (follow || Date.now() < deadline) {
    const response = await fetch(bn0 + "/eth/v1/beacon/light_client/finality_update");
    if (!response.ok) {
      await delay(1500);
      continue;
    }
    const { version, data } = await response.json();
    assert.equal(version, "gloas");
    const obs = header(data.attested_header.beacon),
      fin = header(data.finalized_header.beacon);
    if (fin.slot < minSlot) {
      await delay(1500);
      continue;
    }
    const branch = data.finality_branch;
    const epoch = Buffer.from(branch[0].slice(2), "hex").readBigUInt64LE();
    const observedRoot = await reader.readContract({
      ...contract,
      functionName: "headerRoot",
      args: [obs],
    });
    const firstChildTime = genesisTime + (obs.slot + 1n) * slotSeconds;
    let latest = await reader.getBlock();
    while (latest.timestamp < firstChildTime && Date.now() < deadline) {
      await delay(500);
      latest = await reader.getBlock();
    }
    // EIP-4788 is keyed by the child execution timestamp; skipped slots are legal.
    for (let t = firstChildTime; t <= latest.timestamp; t += slotSeconds) {
      let root;
      try {
        root = (
          await reader.call({
            to: "0x000F3df6D732807Ef1319fB7B8bB8522d0Beac02",
            data: encodeAbiParameters(parseAbiParameters("uint256"), [t]),
          })
        ).data;
      } catch {
        continue;
      }
      if (root !== observedRoot) continue;
      const args = [t, obs, epoch, fin, branch];
      const blockRoot = await reader.readContract({
        ...contract,
        functionName: "headerRoot",
        args: [fin],
      });
      const checkpoint = registeredCheckpoint({
        epoch,
        slot: fin.slot,
        blockRoot,
        stateRoot: fin.stateRoot,
        historyVersion,
      });
      const { id } = checkpoint;
      if (demand)
        await verifyRangeHistory(work, demand.name, demand.facts, checkpoint, {
          requireRegistered: false,
        });
      if (await isRegistered(id, historyVersion)) {
        saveTask(path, { checkpoint });
        return checkpoint;
      }
      const data = encodeFunctionData({
        ...contract,
        functionName: "registerFinalizedCheckpoint",
        args,
      });
      const request = await wallet.prepareTransactionRequest({ account, to: address, data });
      if (
        previous?.raw &&
        (await reader.getTransactionCount({ address: account.address })) === previous.nonce
      ) {
        const old = parseTransaction(previous.raw);
        request.nonce = previous.nonce;
        // Replace a still-pending transaction under both geth fee-cap bump rules.
        const bump = (fee) => (fee * 112n) / 100n + 1n;
        if (request.maxFeePerGas < bump(old.maxFeePerGas))
          request.maxFeePerGas = bump(old.maxFeePerGas);
        if (request.maxPriorityFeePerGas < bump(old.maxPriorityFeePerGas))
          request.maxPriorityFeePerGas = bump(old.maxPriorityFeePerGas);
      }
      const maxFeeWei = request.gas * request.maxFeePerGas;
      assert.ok(
        (await reader.getBalance({ address: account.address })) >= maxFeeWei,
        "checkpoint registration account needs funding",
      );
      const raw = await account.signTransaction({ ...request, chainId: chain.id });
      const task = {
        checkpoint,
        sender: account.address,
        maxFeeWei: String(maxFeeWei),
        nonce: request.nonce,
        observedAt: String(t),
        raw,
      };
      previous = task;
      saveTask(path, task);
      const completed = await reconcile(task);
      if (completed) {
        if (!mode) {
          const first = await reader.getTransactionReceipt({ hash: keccak256(raw) });
          assert.equal(
            registeredCheckpoint(decodeEventLog({ abi: artifact.abi, ...first.logs[0] }).args).id,
            id,
          );
          const again = await mined(
            await wallet.writeContract({
              ...contract,
              functionName: "registerFinalizedCheckpoint",
              args,
            }),
          );
          assert.equal(again.logs.length, 0);
        }
        return completed;
      }
      break;
    }
    await delay(1500);
  }
  throw Error("no usable finalized checkpoint within devnet acceptance window");
}
async function beaconBytes(path, filename) {
  const response = await fetch(bn0 + path, { headers: { Accept: "application/octet-stream" } });
  if (!response.ok) throw Error(path + ": " + response.status);
  writeFileSync(join(directory, filename), Buffer.from(await response.arrayBuffer()));
}
async function opening(checkpoint, target, name, period) {
  const regPath = join(directory, name + "-registration.json");
  save(name + "-registration", checkpoint.registration);
  const anchorState = join(directory, name + ".state.ssz");
  await beaconBytes(
    "/eth/v2/debug/beacon/states/" + checkpoint.registration.Slot,
    name + ".state.ssz",
  );
  const args = [
    "--checkpoint-id",
    checkpoint.id,
    "--registration",
    regPath,
    ...checkpointRuleFlags(checkHistoryCheckpoint(checkpoint, approved, auth)),
  ];
  const run = (command, ...flags) =>
    execFileSync(...checkpointRecoveryCommand([command, ...args, ...flags]), {
      encoding: "utf8",
    });
  if (name === "recent") {
    // The registered block itself is outside its state's historical ring.
    const path = "/eth/v2/beacon/blocks/" + checkpoint.registration.BlockRoot;
    await beaconBytes(path, "recent.block.ssz");
    const signed = await (await fetch(bn0 + path)).json();
    assert.equal(signed.version, "gloas");
    const parent = signed.data.message.body.signed_execution_payload_bid.message.parent_block_hash;
    const block = await reader.request({ method: "eth_getBlockByHash", params: [parent, false] });
    assert.equal(block.hash, parent);
    save("recent.execution", block);
    run("verify-block", join(directory, "recent.block.ssz"), parent);
  }
  const proof = join(directory, name + "-opening.json");
  writeFileSync(
    proof,
    run(
      "build",
      "--slot",
      String(target),
      "--block",
      join(directory, "target.block.ssz"),
      "--state",
      anchorState,
      "--execution",
      join(directory, "target.execution.json"),
      ...period,
    ),
  );
  return run("verify", proof).trim();
}
async function auditRegistrations() {
  const finalized = await reader.getBlock({ blockTag: "finalized" });
  const tasks = `registration-${network}-${address}-`;
  const observations = `inclusion-${network}-${address}-`;
  const ids = new Set(),
    attempts = [],
    demands = [];
  for (const file of readdirSync(directory)) {
    if (!file.endsWith(".json")) continue;
    if (file.startsWith(tasks)) {
      const task = readTask(join(directory, file));
      ids.add(task.checkpoint.id);
      attempts.push(task);
    }
    if (file.startsWith("range-") || file.startsWith("accepted-")) {
      const demand = readTask(join(directory, file));
      if (demand.network === network && demand.registry === address) demands.push(demand);
    }
    if (file.startsWith(observations)) ids.add(file.slice(observations.length, -5));
  }
  const events = await reader.getContractEvents({
    ...contract,
    eventName: "CheckpointRegistered",
    fromBlock: BigInt(route.fromBlock),
    toBlock: "latest",
    strict: true,
  });
  const byID = new Map(events.map((event) => [registeredCheckpoint(event.args).id, event]));
  assert.equal(byID.size, events.length, "duplicate checkpoint registration");
  for (const id of ids) {
    const path = join(directory, observations + id + ".json");
    const previous = readTask(path);
    const status = registrationStatus(previous, byID.get(id) ?? null, finalized);
    if (status !== previous) saveTask(path, status);
  }
  const [head, balance, nonce] = await Promise.all([
    reader.getBlock(),
    reader.getBalance({ address: route.registrar }),
    reader.getTransactionCount({ address: route.registrar }),
  ]);
  const queues = registrationBacklog({
    demands,
    attempts,
    registered: byID,
    balance,
    timestamp: head.timestamp,
    slotSeconds,
    warningSlots: BigInt(spec.SLOTS_PER_EPOCH),
  });
  const report = {
    registry: address,
    account: route.registrar,
    balanceWei: String(balance),
    nonce,
    block: head.hash,
    ...queues,
  };
  saveTask(join(directory, "registration-status.json"), report);
  if (report.alerts.length) console.error(JSON.stringify(report));
}
// The finalized settlement events are authoritative even if a submitter died
// before saving its local receipt, or another authorized prover submitted it.
async function consumeAccepted() {
  const finalized = await reader.getBlock({ blockTag: "finalized" });
  const settlement = {
    address: route.address,
    abi: JSON.parse(readFileSync("contracts/out/L1Settlement.sol/L1Settlement.json")).abi,
  };
  await discoverAcceptedDemands(directory, reader, finalized, settlement, route);
  await auditRegistrations();
  const pending = await collectAcceptedDemands(directory, route, collectEndpoint);
  for (const [file, error] of pending) if (error) console.error(file, error);
  return pending;
}

async function collectEndpoint(path, demand) {
  if (demand.completed) {
    try {
      const verified = nativeAccepted(work, demand.acceptedID, demand.checkpoint.id);
      verifyDemandResult(demand, {
        acceptedID: demand.acceptedID,
        checkpoint: demand.checkpoint.id,
        verified,
      });
      return true;
    } catch {
      delete demand.completed;
      saveTask(path, demand);
    }
  }
  let checkpoint = demand.checkpoint;
  if (!checkpoint || !(await isRegistered(checkpoint.id, checkpoint.registration.HistoryVersion))) {
    const slot = (BigInt(demand.requestedAt) - genesisTime) / slotSeconds;
    checkpoint = await register(BigInt(demand.nextSlot ?? slot + 4n));
    demand.checkpoint = checkpoint;
    saveTask(path, demand);
  }
  try {
    execFileSync(
      process.execPath,
      ["tools/da/accepted-evidence.mjs", work, "accepted-demand", demand.acceptedID],
      { stdio: "inherit" },
    );
  } catch (error) {
    if (error.status !== 75) throw error;
    demand.nextSlot = String(BigInt(checkpoint.registration.Slot) + 1n);
    demand.checkpoint = null;
    saveTask(path, demand);
    return false;
  }
  const verified = nativeAccepted(work, demand.acceptedID, checkpoint.id);
  verifyDemandResult(demand, {
    acceptedID: demand.acceptedID,
    checkpoint: checkpoint.id,
    verified,
  });
  demand.completed = { checkpoint: checkpoint.id, height: demand.height };
  saveTask(path, demand);
  return true;
}
if (audit) {
  await auditRegistrations();
} else if (consume) {
  const expected = process.argv[4];
  if (expected) assert.match(expected, /^0x[0-9a-fA-F]{64}$/);
  const deadline = Date.now() + 900000;
  for (;;) {
    const pending = await consumeAccepted();
    await auditRegistrations();
    if (!expected && pending.size)
      throw new AggregateError(
        Array.from(pending, ([file, error]) => error ?? Error(file + " awaits a later checkpoint")),
        "native evidence collection incomplete",
      );
    const failure = pending.get("accepted-" + expected + ".json");
    if (failure) throw failure;
    if (!expected || readTask(join(directory, "accepted-" + expected + ".json"))?.completed) break;
    if (Date.now() >= deadline) throw Error("accepted finality demand pending: " + expected);
    await delay(1500);
  }
} else if (follow) {
  const cursor = join(directory, `follow-${network}-${address}.json`);
  for (;;) {
    await consumeAccepted();
    await auditRegistrations();
    const prior = readTask(cursor);
    // Recheck the latest unfinalized inclusion after restart or a canonical reorg.
    const min =
      prior &&
      (await isRegistered(prior.checkpoint.id, prior.checkpoint.registration.HistoryVersion))
        ? BigInt(prior.checkpoint.registration.Slot) + 1n
        : BigInt(prior?.minSlot ?? 1);
    const checkpoint = await register(min);
    saveTask(cursor, { minSlot: String(min), checkpoint });
  }
} else if (settlementRun) {
  mkdirSync(directory, { recursive: true });
  const rangeName = process.argv[4] === "--range" ? process.argv[5] : undefined;
  let minSlot = 1n,
    demand,
    demandPath,
    record;
  if (rangeName) {
    const { BatchCommitment, Facts } = parseProtocolJSON(
      readFileSync(join(work, rangeName + ".inputs.json")),
    );
    assert.ok(Facts.length > 0, "range has no history facts");
    for (const fact of Facts) if (BigInt(fact.Slot) > minSlot) minSlot = BigInt(fact.Slot);
    demand = { name: rangeName, facts: Facts, batchCommitment: BatchCommitment };
    demandPath = join(directory, `range-${BatchCommitment}.json`);
    record = readTask(demandPath);
    if (record) {
      assert.equal(record.registry, address);
      assert.equal(record.network, network);
      assert.deepEqual(record.facts, Facts, "frozen range history facts changed");
    } else {
      record = {
        batchCommitment: BatchCommitment,
        facts: Facts,
        registry: address,
        network,
        requestedAt: String((await reader.getBlock()).timestamp),
        checkpointID: null,
      };
      saveTask(demandPath, record);
    }
  } else {
    minSlot = BigInt(process.argv[4] ?? 1);
  }
  const checkpoint = await register(minSlot, demand);
  if (demand)
    saveTask(demandPath, {
      ...record,
      historyVersion: checkpoint.registration.HistoryVersion,
      checkpointID: checkpoint.id,
    });
  save(mode, checkpoint);
} else if (resume) {
  const baseline = json("baseline");
  assert.equal(baseline.network, network);
  assert.equal(
    await isRegistered(baseline.recentID, json("recent-registration").HistoryVersion),
    true,
  );
  const checkpoint = await register(BigInt(baseline.target + windowSlots + 1));
  const nonceAfter = await reader.getTransactionCount({ address: account.address });
  assert.deepEqual(await register(BigInt(baseline.target + windowSlots + 1)), checkpoint);
  assert.equal(await reader.getTransactionCount({ address: account.address }), nonceAfter);
  const end = historicalBoundary(spec.PRESET_BASE, checkpoint.registration.Slot, baseline.target);
  assert.notEqual(end, null);
  await beaconBytes("/eth/v2/debug/beacon/states/" + end, "period.state.ssz");
  const restored = await opening(checkpoint, baseline.target, "historical", [
    "--period",
    join(directory, "period.state.ssz"),
  ]);
  assert.equal(restored, baseline.anchor);
  const header = await replica.getBlock({ blockNumber: BigInt(baseline.anchor.split(" ")[0]) });
  assert.equal(header.hash, baseline.anchor.split(" ")[1]);
  const finalized = await fetch(
    bn1 + "/eth/v1/beacon/headers/" + checkpoint.registration.BlockRoot,
  );
  assert.ok(finalized.ok);
  const peer = await finalized.json();
  assert.equal(peer.data.canonical, true);
  assert.equal(peer.execution_optimistic, false);
  assert.equal(peer.data.header.message.state_root, checkpoint.registration.StateRoot);
  assert.equal(
    await isRegistered(checkpoint.id, checkpoint.registration.HistoryVersion, replica),
    true,
  );
  const events = await replica.getContractEvents({
    ...contract,
    eventName: "CheckpointRegistered",
    fromBlock: 0n,
    toBlock: "latest",
    strict: true,
  });
  for (const id of [baseline.recentID, checkpoint.id]) {
    assert.equal(events.filter((event) => event.args.id === id).length, 1);
  }
  save(
    "registrations",
    events.map(({ args, transactionHash, blockHash }) => ({
      id: registeredCheckpoint(args).id,
      historyVersion: args.historyVersion,
      slot: args.slot,
      epoch: args.epoch,
      stateRoot: args.stateRoot,
      blockRoot: args.blockRoot,
      transactionHash,
      blockHash,
    })),
  );
  save("result", {
    ...baseline,
    checkpoint: checkpoint.registration.Slot,
    historicalID: checkpoint.id,
    restored,
  });
  console.log(JSON.stringify(json("result")));
} else {
  const recent = await register(
    mode === "capture-window"
      ? BigInt(
          JSON.parse(readFileSync(join(work, "source/evidence.json"))).light.data.finalized_header
            .beacon.slot,
        ) + 1n
      : 1n,
  );
  if (mode === "capture-window") {
    mkdirSync(directory, { recursive: true });
    const evidence = JSON.parse(readFileSync(join(work, "source/evidence.json")));
    const target = Number(evidence.light.data.finalized_header.beacon.slot);
    const path = "/eth/v2/beacon/blocks/" + target;
    await beaconBytes(path, "target.block.ssz");
    const { version, data } = await (await fetch(bn0 + path)).json();
    assert.equal(version, "gloas");
    const hash = data.message.body.signed_execution_payload_bid.message.parent_block_hash;
    assert.equal(hash, evidence.header.hash);
    const el = await reader.request({ method: "eth_getBlockByHash", params: [hash, false] });
    save("target.execution", el);
    const anchor = await opening(recent, target, "recent", []);
    assert.equal(anchor, BigInt(el.number) + " " + hash);
    save("baseline", { network, registry: address, recentID: recent.id, target, anchor });
    console.log(JSON.stringify(json("baseline")));
  }
}
