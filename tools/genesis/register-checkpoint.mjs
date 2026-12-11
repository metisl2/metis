import { checkpointRecoveryCommand } from "../go-command.mjs";
import { verifyRangeHistory } from "../da/range-history.mjs";
import { parseProtocolJSON } from "../da/protocol-json.mjs";
import {
  discoverAcceptedDemands,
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
import { existsSync, mkdirSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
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
const supply = mode === "supply-executor";
const consume = mode === "consume-accepted" || supply;
const settlementRun =
  audit || follow || consume || mode === "settlement-fulu" || mode === "settlement-gloas";
const route = settlementRun && JSON.parse(readFileSync(join(work, "route.json")));
const directory = join(work, "window");
const resume = mode === "recover-window";

const json = (name) => JSON.parse(readFileSync(join(directory, name + ".json")));
const save = (name, value) =>
  writeFileSync(join(directory, name + ".json"), JSON.stringify(value, null, 2) + "\n");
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
const account = audit
  ? undefined
  : settlementRun
    ? privateKeyToAccount(readFileSync(join(work, "registrar.key"), "utf8").trim())
    : mnemonicToAccount("test test test test test test test test test test test junk");
if (settlementRun && !audit)
  assert.equal(account.address, route.registrar, "incorrect registration account");
const wallet = createWalletClient({ account, chain, transport: http(el0) });
const network = (await reader.getBlock({ blockNumber: 0n })).hash;
const instance = settlementRun
  ? keccak256(stringToHex("Metis.Dev.HistoryRegistry"))
  : keccak256(stringToHex("Metis.HistoryRegistry.Devnet"));
const profile = settlementRun
  ? keccak256(stringToHex("Metis.Dev.HistoryProfile"))
  : keccak256(stringToHex("Metis.History.FuluGloas.Devnet"));
const domain = keccak256(stringToHex("METIS_HISTORY_CHECKPOINT_V1"));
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
const windowSlots = Number(spec.SLOTS_PER_HISTORICAL_ROOT);
mkdirSync(directory, { recursive: true });
const deploymentPath = join(directory, "registry-" + network + ".json");
const knownAddress = settlementRun
  ? route.registry
  : resume
    ? json("baseline").registry
    : readTask(deploymentPath)?.address;
const address =
  knownAddress ??
  (
    await mined(
      await wallet.deployContract({
        abi: artifact.abi,
        bytecode: artifact.bytecode.object,
        args: [
          network,
          instance,
          profile,
          BigInt(spec.GLOAS_FORK_EPOCH),
          BigInt(spec.SLOTS_PER_EPOCH),
        ],
      }),
    )
  ).contractAddress;
if (!knownAddress) saveTask(deploymentPath, { address });
const contract = { address, abi: artifact.abi };
function header(h) {
  return {
    slot: BigInt(h.slot),
    proposerIndex: BigInt(h.proposer_index),
    parentRoot: h.parent_root,
    stateRoot: h.state_root,
    bodyRoot: h.body_root,
  };
}

const forkSlot = BigInt(spec.GLOAS_FORK_EPOCH) * BigInt(spec.SLOTS_PER_EPOCH);
const genesis = await (await fetch(bn0 + "/eth/v1/beacon/genesis")).json();
const genesisTime = BigInt(genesis.data.genesis_time),
  slotSeconds = BigInt(spec.SECONDS_PER_SLOT);
async function register(gloas, minSlot = 1n, demand) {
  const path = join(
    directory,
    `registration-${network}-${address}-${gloas === null ? "all" : gloas ? "gloas" : "fulu"}-${minSlot}${demand ? "-" + demand.batchID : ""}.json`,
  );
  const reconcile = (task) =>
    reconcileRegistration(task, {
      registered: (id) =>
        reader.readContract({ ...contract, functionName: "registered", args: [id] }),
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
    const completed = await reconcile(previous);
    if (completed) {
      if (demand) await verifyRangeHistory(work, demand.name, demand.facts, completed);
      return completed;
    }
  }
  if (demand || gloas === null) {
    const events = await reader.getContractEvents({
      ...contract,
      eventName: "CheckpointRegistered",
      fromBlock: BigInt(route.fromBlock),
      toBlock: "latest",
      strict: true,
    });
    for (const { args } of events) {
      if (args.slot < minSlot || (gloas !== null && args.slot >= forkSlot !== gloas)) continue;
      const checkpoint = {
        id: args.id,
        registration: {
          Network: network,
          Instance: instance,
          Profile: profile,
          Epoch: Number(args.epoch),
          Slot: Number(args.slot),
          BlockRoot: args.blockRoot,
          StateRoot: args.stateRoot,
        },
      };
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
    const { data } = await response.json();
    const obs = header(data.attested_header.beacon),
      fin = header(data.finalized_header.beacon);
    if (fin.slot < minSlot || (gloas !== null && fin.slot >= forkSlot !== gloas)) {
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
      const id = keccak256(
        encodeAbiParameters(
          parseAbiParameters("bytes32,bytes32,bytes32,uint64,uint64,bytes32,bytes32,bytes32"),
          [domain, network, instance, epoch, fin.slot, blockRoot, fin.stateRoot, profile],
        ),
      );
      const checkpoint = {
        id,
        registration: {
          Network: network,
          Instance: instance,
          Profile: profile,
          Epoch: Number(epoch),
          Slot: Number(fin.slot),
          BlockRoot: blockRoot,
          StateRoot: fin.stateRoot,
        },
      };
      if (demand)
        await verifyRangeHistory(work, demand.name, demand.facts, checkpoint, {
          requireRegistered: false,
        });
      if (await reader.readContract({ ...contract, functionName: "registered", args: [id] })) {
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
          assert.equal(decodeEventLog({ abi: artifact.abi, ...first.logs[0] }).args.id, id);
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
    "--preset",
    spec.PRESET_BASE,
    "--gloas-epoch",
    spec.GLOAS_FORK_EPOCH,
  ];
  const run = (command, ...flags) =>
    execFileSync(...checkpointRecoveryCommand([command, ...args, ...flags]), {
      encoding: "utf8",
    });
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
  const byID = new Map(events.map((event) => [event.args.id, event]));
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
  const finality = {
    address: route.finality,
    abi: JSON.parse(
      readFileSync("contracts/out/L1AcceptedFinalityVerifier.sol/L1AcceptedFinalityVerifier.json"),
    ).abi,
    functionName: "isAcceptedFinalized",
  };
  for (const file of readdirSync(directory).filter(
    (f) => f.startsWith("accepted-") && f.endsWith(".json"),
  )) {
    const path = join(directory, file),
      demand = readTask(path);
    if (
      demand.network !== network ||
      demand.settlement !== route.address ||
      (supply ? demand.executorSupplied : demand.completed)
    )
      continue;
    const check = { ...finality, args: [demand.acceptedID] };
    let checkpoint = demand.checkpoint;
    if (
      !checkpoint ||
      !(await reader.readContract({
        ...contract,
        functionName: "registered",
        args: [checkpoint.id],
      }))
    ) {
      const slot = (BigInt(demand.requestedAt) - genesisTime) / slotSeconds;
      checkpoint = await register(null, BigInt(demand.nextSlot ?? slot + 4n));
      demand.checkpoint = checkpoint;
      saveTask(path, demand);
    }
    const resultPath = join(
      work,
      "accepted-finality",
      demand.acceptedID + "." + checkpoint.id + ".result.json",
    );
    const prefix = join(work, "accepted-finality", demand.acceptedID + "." + checkpoint.id);
    const evidencePath = prefix + ".evidence.json";
    const registrationPath = join(work, "accepted-finality", checkpoint.id + ".registration.json");
    const first = readTask(
      join(work, "accepted-finality", demand.acceptedID + ".authentication.json"),
    );
    const inclusion = first && (await receipt(first.transactionHash));
    if (
      ![resultPath, evidencePath, registrationPath].every(existsSync) ||
      (!supply &&
        (!inclusion ||
          inclusion.blockHash !== first.blockHash ||
          !(await reader.readContract(check))))
    ) {
      try {
        execFileSync(
          process.execPath,
          [
            "tools/da/accepted-evidence.mjs",
            work,
            "accepted-demand",
            demand.acceptedID,
            ...(supply ? ["--wallet-finality"] : []),
          ],
          { stdio: "inherit" },
        );
      } catch (error) {
        if (error.status !== 75) throw error;
        demand.nextSlot = String(BigInt(checkpoint.registration.Slot) + 1n);
        demand.checkpoint = null;
        saveTask(path, demand);
        continue;
      }
    }
    const result = parseProtocolJSON(readFileSync(resultPath));
    verifyDemandResult(demand, result);
    if (supply || (await reader.readContract({ ...check, blockNumber: finalized.number }))) {
      const verified = parseProtocolJSON(
        execFileSync(
          ...checkpointRecoveryCommand([
            "verify-accepted",
            "--registration",
            registrationPath,
            "--checkpoint-id",
            checkpoint.id,
            "--preset",
            spec.PRESET_BASE,
            "--gloas-epoch",
            spec.GLOAS_FORK_EPOCH,
            "--route",
            join(work, "route.json"),
            "--accepted-id",
            demand.acceptedID,
            "--accepted-evidence",
            evidencePath,
          ]),
          { encoding: "utf8" },
        ),
      );
      verifyDemandResult(demand, { ...result, verified });
      if (supply) {
        const inbox = join(work, "executor-demands");
        mkdirSync(inbox, { recursive: true });
        saveTask(join(inbox, demand.acceptedID + "." + checkpoint.id + ".json"), {
          acceptedID: demand.acceptedID,
          height: String(demand.height),
          checkpoint: checkpoint.id,
        });
        demand.executorSupplied = checkpoint.id;
      } else {
        demand.completed = { blockNumber: String(finalized.number), blockHash: finalized.hash };
      }
      saveTask(path, demand);
    }
  }
}
if (audit) {
  await auditRegistrations();
} else if (consume) {
  const expected = process.argv[4];
  if (expected) assert.match(expected, /^0x[0-9a-fA-F]{64}$/);
  const deadline = Date.now() + 900000;
  for (;;) {
    await consumeAccepted();
    await auditRegistrations();
    if (
      !expected ||
      readTask(join(directory, "accepted-" + expected + ".json"))?.[
        supply ? "executorSupplied" : "completed"
      ]
    )
      break;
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
      (await reader.readContract({
        ...contract,
        functionName: "registered",
        args: [prior.checkpoint.id],
      }))
        ? BigInt(prior.checkpoint.registration.Slot) + 1n
        : BigInt(prior?.minSlot ?? 1);
    const checkpoint = await register(null, min);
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
    const { Prepared, Facts } = parseProtocolJSON(
      readFileSync(join(work, rangeName + ".inputs.json")),
    );
    assert.ok(Facts.length > 0, "range has no history facts");
    for (const fact of Facts) if (BigInt(fact.Slot) > minSlot) minSlot = BigInt(fact.Slot);
    demand = { name: rangeName, facts: Facts, batchID: Prepared.ID };
    demandPath = join(directory, `range-${Prepared.ID}.json`);
    record = readTask(demandPath);
    if (record) {
      assert.equal(record.registry, address);
      assert.equal(record.network, network);
      assert.equal(record.profile, profile);
      assert.deepEqual(record.facts, Facts, "frozen range history facts changed");
    } else {
      record = {
        batchID: Prepared.ID,
        facts: Facts,
        registry: address,
        network,
        profile,
        requestedAt: String((await reader.getBlock()).timestamp),
        checkpointID: null,
      };
      saveTask(demandPath, record);
    }
  } else {
    minSlot = BigInt(process.argv[4] ?? 1);
  }
  const checkpoint = await register(mode === "settlement-gloas", minSlot, demand);
  if (demand) saveTask(demandPath, { ...record, checkpointID: checkpoint.id });
  save(mode, checkpoint);
} else if (resume) {
  const baseline = json("baseline");
  assert.equal(baseline.network, network);
  assert.equal(
    await reader.readContract({
      ...contract,
      functionName: "registered",
      args: [baseline.recentID],
    }),
    true,
  );
  const checkpoint = await register(true, BigInt(baseline.target + windowSlots + 1));
  const nonceAfter = await reader.getTransactionCount({ address: account.address });
  assert.deepEqual(await register(true, BigInt(baseline.target + windowSlots + 1)), checkpoint);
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
    await replica.readContract({ ...contract, functionName: "registered", args: [checkpoint.id] }),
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
      id: args.id,
      slot: Number(args.slot),
      epoch: Number(args.epoch),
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
  await register(false);
  const recent = await register(true);
  if (mode === "capture-window") {
    mkdirSync(directory, { recursive: true });
    const evidence = JSON.parse(readFileSync(join(work, "source/evidence.json")));
    const target = Number(evidence.light.data.finalized_header.beacon.slot);
    const path = "/eth/v2/beacon/blocks/" + target;
    await beaconBytes(path, "target.block.ssz");
    const { data } = await (await fetch(bn0 + path)).json();
    const hash = data.message.body.execution_payload.block_hash;
    assert.equal(hash, evidence.header.hash);
    const el = await reader.request({ method: "eth_getBlockByHash", params: [hash, false] });
    save("target.execution", el);
    const anchor = await opening(recent, target, "recent", []);
    assert.equal(anchor, BigInt(el.number) + " " + hash);
    save("baseline", { network, registry: address, recentID: recent.id, target, anchor });
    console.log(JSON.stringify(json("baseline")));
  }
}
