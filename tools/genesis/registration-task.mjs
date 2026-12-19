// Resume the exact signed transaction before selecting another finalized checkpoint.
import assert from "node:assert/strict";
import {
  closeSync,
  fsyncSync,
  openSync,
  readdirSync,
  readFileSync,
  renameSync,
  writeFileSync,
} from "node:fs";
import { dirname, join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { keccak256 } from "viem";
import { parseProtocolJSON, stringifyProtocolJSON } from "../da/protocol-json.mjs";

export function readTask(path) {
  try {
    return parseProtocolJSON(readFileSync(path, "utf8"));
  } catch (error) {
    if (error.code === "ENOENT") return null;
    throw error;
  }
}

export function saveTask(path, task, encode = stringifyProtocolJSON) {
  const temporary = path + "." + process.pid + ".tmp";
  const fd = openSync(temporary, "w", 0o600);
  try {
    writeFileSync(fd, encode(task) + "\n");
    fsyncSync(fd);
  } finally {
    closeSync(fd);
  }
  renameSync(temporary, path);
  const directory = openSync(dirname(path), "r");
  try {
    fsyncSync(directory);
  } finally {
    closeSync(directory);
  }
}

export async function reconcileRegistration(
  task,
  { registered, receipt, nonce, replace, publish, wait },
) {
  for (;;) {
    if (await registered(task.checkpoint.id)) return task.checkpoint;
    if (!task.raw) return null; // Another submitter's registration was orphaned.
    const hash = keccak256(task.raw);
    let mined = await receipt(hash);
    if (!mined) {
      if ((await nonce()) > task.nonce) {
        return (await registered(task.checkpoint.id)) ? task.checkpoint : null;
      }
      if (await replace()) return null;
      await publish(task.raw, hash);
      mined = await wait(hash);
      if (!mined) continue;
      if (mined.transactionHash !== hash) {
        return (await registered(task.checkpoint.id)) ? task.checkpoint : null;
      }
    }
    if (mined.status === "reverted") return null;
    if (await registered(task.checkpoint.id)) return task.checkpoint;
    // Registration and receipt are separate RPC reads. An orphaned receipt reopens the task.
    const canonical = await receipt(hash);
    assert.ok(
      !canonical || canonical.blockHash !== mined.blockHash,
      "mined registration missing on canonical chain",
    );
  }
}

// An idempotent registration can have been included by any sender. Its unique
// registry event identifies the transaction that actually created the record.
export function registrationStatus(previous, event, finalized) {
  const inclusion = event && {
    blockNumber: String(event.blockNumber),
    blockHash: event.blockHash,
    transactionHash: event.transactionHash,
  };
  if (event?.blockNumber === finalized.number) {
    assert.equal(
      event.blockHash,
      finalized.hash,
      "finalized block differs from registry inclusion",
    );
  }
  if (previous?.finalized) {
    assert.deepEqual(inclusion, previous.inclusion, "finalized registry inclusion changed");
    return previous;
  }
  if (!inclusion) return { inclusion: null, finalized: null };
  return {
    inclusion,
    finalized:
      event.blockNumber <= finalized.number
        ? { blockNumber: String(finalized.number), blockHash: finalized.hash }
        : null,
  };
}

// Only finalized RangeAccepted events enter the concrete-record queue. Save each
// demand before advancing the scan cursor so an interrupted scan is repeatable.
export function acceptedDemand(previous, identity) {
  if (previous) {
    for (const [key, value] of Object.entries(identity)) {
      assert.equal(previous[key], value, "finalized acceptance changed: " + key);
    }
    return previous;
  }
  return { ...identity, checkpoint: null, nextSlot: null, completed: null };
}

export async function discoverAcceptedDemands(directory, reader, finalized, settlement, route) {
  const cursorPath = join(directory, `acceptedscan-${route.genesisHash}-${route.address}.json`);
  const prior = readTask(cursorPath);
  if (prior) {
    const saved = await reader.getBlock({ blockNumber: BigInt(prior.number) });
    assert.equal(saved.hash, prior.hash, "finalized acceptance scan reorganized");
  }
  let from = prior ? BigInt(prior.number) + 1n : BigInt(route.fromBlock);
  while (from <= finalized.number) {
    const end = from + 1023n < finalized.number ? from + 1023n : finalized.number;
    const events = await reader.getContractEvents({
      ...settlement,
      eventName: "RangeAccepted",
      fromBlock: from,
      toBlock: end,
      strict: true,
    });
    for (const event of events) {
      const block = await reader.getBlock({ blockNumber: event.blockNumber });
      assert.equal(block.hash, event.blockHash);
      const path = join(directory, "accepted-" + event.args.acceptedID + ".json");
      const existing = readTask(path);
      const demand = acceptedDemand(existing, {
        network: route.genesisHash,
        metisNetwork: route.network,
        registry: route.registry,
        settlement: route.address,
        instance: route.instance,
        acceptedID: event.args.acceptedID,
        height: String(event.args.end),
        blockID: event.args.post.consensusBlockID,
        blockNumber: String(block.number),
        blockHash: block.hash,
        transactionHash: event.transactionHash,
        requestedAt: String(block.timestamp),
      });
      if (!existing) saveTask(path, demand);
    }
    const block =
      end === finalized.number ? finalized : await reader.getBlock({ blockNumber: end });
    saveTask(cursorPath, { number: String(end), hash: block.hash });
    from = end + 1n;
  }
}

// A checkpoint may be valid but still precede the requested record. Keep
// that endpoint pending while continuing with independently verifiable jobs.
export async function collectAcceptedDemands(directory, route, collectEndpoint) {
  const verifiedByHeight = new Map();
  const pending = new Map();
  const files = readdirSync(directory)
    .filter((name) => /^accepted-0x[\da-f]{64}\.json$/i.test(name))
    .sort();
  for (const file of files) {
    const path = join(directory, file);
    let demand;
    try {
      demand = readTask(path);
      if (
        demand.network !== route.genesisHash ||
        demand.registry !== route.registry ||
        demand.metisNetwork !== route.network ||
        demand.settlement !== route.address ||
        demand.instance !== route.instance
      )
        continue;
      if (!(await collectEndpoint(path, demand))) {
        pending.set(file, null);
        continue;
      }
    } catch (error) {
      pending.set(file, error);
      continue;
    }
    const old = verifiedByHeight.get(demand.height);
    if (old && old !== demand.acceptedID) {
      saveTask(
        join(
          directory,
          "conflict-" + route.network + "-" + route.instance + "-" + demand.height + ".json",
        ),
        [old, demand.acceptedID],
      );
      throw Error("conflicting verified Accepted records at H" + demand.height);
    }
    verifiedByHeight.set(demand.height, demand.acceptedID);
  }
  return pending;
}

export function verifyDemandResult(demand, result) {
  assert.equal(result.acceptedID, demand.acceptedID);
  assert.equal(result.checkpoint, demand.checkpoint.id);
  assert.equal(BigInt(result.verified.H), BigInt(demand.height));
  assert.equal(result.verified.BlockID, demand.blockID);
}

export const beaconRootWindowSlots = 8191n;

export function registrationBacklog({
  demands,
  attempts,
  registered,
  balance,
  timestamp,
  slotSeconds,
  warningSlots,
}) {
  const pending = demands.filter((demand) =>
    demand.acceptedID ? !demand.completed : !registered.has(demand.checkpointID),
  );
  const oldestSlotAge = pending.reduce((age, demand) => {
    const slots = (timestamp - BigInt(demand.requestedAt)) / slotSeconds;
    return slots > age ? slots : age;
  }, 0n);
  const alerts = [];
  if (pending.length && balance === 0n) alerts.push("registration account empty");
  if (oldestSlotAge >= warningSlots) alerts.push("registration backlog");
  const outstanding = attempts.filter((task) => task.raw && !registered.has(task.checkpoint.id));
  for (const task of outstanding) {
    if (balance < BigInt(task.maxFeeWei))
      alerts.push("insufficient registration balance: " + task.checkpoint.id);
    const slotsLeft = beaconRootWindowSlots - (timestamp - BigInt(task.observedAt)) / slotSeconds;
    if (slotsLeft <= warningSlots)
      alerts.push("registration window closing: " + task.checkpoint.id);
  }
  return {
    pending: pending.map((demand) => demand.acceptedID ?? demand.batchCommitment),
    oldestWaitSlots: String(oldestSlotAge),
    alerts,
  };
}

// The independent history reader can lag the submitter EL by a payload after inclusion.
export async function waitForRegistration(reader, contract, id, expectedVersion) {
  const deadline = Date.now() + 120_000;
  for (;;) {
    const version = await reader.readContract({
      ...contract,
      functionName: "checkpointVersions",
      args: [id],
    });
    if (version !== 0) {
      assert.equal(version, expectedVersion, "registered History version mismatch");
      return version;
    }
    if (Date.now() >= deadline) throw Error("checkpoint unavailable on history reader: " + id);
    await delay(500);
  }
}
