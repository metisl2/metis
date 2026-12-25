import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { keccak256 } from "viem";
import { historyCheckpointID, checkHistoryCheckpoint } from "./checkpoint.mjs";
import {
  acceptedDemand,
  discoverAcceptedDemands,
  collectAcceptedDemands,
  verifyDemandResult,
  readTask,
  saveTask,
  reconcileRegistration,
  registrationStatus,
  registrationBacklog,
  waitForRegistration,
  beaconRootWindowSlots,
} from "./registration-task.mjs";

test("reject an obsolete registration mode before opening a network or deployment", () => {
  const command = fileURLToPath(new URL("./register-checkpoint.mjs", import.meta.url));
  assert.throws(
    () =>
      execFileSync(process.execPath, [command, "unused", "settlement-gloas", "--range", "first"], {
        stdio: "pipe",
      }),
    /unsupported checkpoint mode/,
  );
});

test("recover before broadcast, after inclusion and after an orphaned registration", async (t) => {
  const dir = mkdtempSync(join(tmpdir(), "metis-registration-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const file = join(dir, "task.json");
  assert.equal(readTask(file), null);
  const task = { checkpoint: { id: "checkpoint" }, raw: "0x1234", nonce: 7 };
  saveTask(file, task);
  let included = false;
  const sent = [];
  const chain = {
    registered: (id) => included && id === task.checkpoint.id,
    receipt: () => null,
    replace: () => false,
    nonce: () => 7,
    publish: (raw, hash) => {
      assert.equal(hash, keccak256(raw));
      sent.push(raw);
    },
    wait: () => {
      included = true;
      return { status: "success", transactionHash: keccak256(task.raw) };
    },
  };
  // Inclusion can take longer than one process lifetime. Preserve the pending identity.
  await assert.rejects(
    reconcileRegistration(readTask(file), {
      ...chain,
      wait: () => {
        throw new Error("interrupted while pending");
      },
    }),
    /interrupted while pending/,
  );
  assert.deepEqual(readTask(file), task);
  for (const expected of [2, 2, 3]) {
    if (expected === 3) included = false;
    assert.deepEqual(await reconcileRegistration(readTask(file), chain), task.checkpoint);
    assert.equal(sent.length, expected);
  }
  assert.deepEqual(sent, [task.raw, task.raw, task.raw]);
  included = false;
  for (const state of [
    { replace: () => true },
    { nonce: () => 8 },
    { receipt: () => ({ status: "reverted" }) },
  ]) {
    assert.equal(await reconcileRegistration(readTask(file), { ...chain, ...state }), null);
  }
  assert.equal(sent.length, 3);
});

test("a successful same-nonce replacement only completes the checkpoint it registered", async () => {
  const task = { checkpoint: { id: "checkpoint" }, raw: "0x1234", nonce: 7 };
  const chain = {
    registered: () => false,
    receipt: () => null,
    nonce: () => task.nonce,
    replace: () => false,
    publish: () => {},
    wait: () => ({ transactionHash: keccak256("0x5678"), status: "success" }),
  };
  assert.equal(await reconcileRegistration(task, chain), null);
});

test("timeout reconciles the persisted nonce before another broadcast", async () => {
  const task = { checkpoint: { id: "checkpoint" }, raw: "0x1234", nonce: 7 };
  let published = 0;
  assert.equal(
    await reconcileRegistration(task, {
      registered: () => false,
      receipt: () => null,
      nonce: () => task.nonce + published,
      replace: () => false,
      publish: () => {
        published++;
      },
      wait: () => null,
    }),
    null,
  );
  assert.equal(published, 1);
});

test("an orphaned receipt reopens the same persisted registration", async () => {
  const task = { checkpoint: { id: "checkpoint" }, raw: "0x1234", nonce: 7 };
  const hash = keccak256(task.raw);
  let sent = 0;
  let registered = false;
  const result = await reconcileRegistration(task, {
    receipt: () => null,
    registered: () => registered,
    nonce: () => task.nonce,
    replace: () => false,
    publish: (raw) => {
      assert.equal(raw, task.raw);
      sent++;
    },
    wait: () => {
      registered = sent === 2;
      return { status: "success", transactionHash: hash, blockHash: registered ? "new" : "orphan" };
    },
  });
  assert.equal(sent, 2);
  assert.deepEqual(result, task.checkpoint);
});

test("registration inclusion can be orphaned until finalized", () => {
  const event = { blockNumber: 8n, blockHash: "included", transactionHash: "first" };
  const early = { number: 7n, hash: "parent" };
  const observed = registrationStatus(null, event, early);
  assert.deepEqual(observed, {
    inclusion: { blockNumber: "8", blockHash: "included", transactionHash: "first" },
    finalized: null,
  });
  const orphaned = registrationStatus(observed, null, early);
  assert.deepEqual(orphaned, { inclusion: null, finalized: null });
  const replacement = { blockNumber: 10n, blockHash: "winner", transactionHash: "second" };
  const final = registrationStatus(orphaned, replacement, { number: 10n, hash: "winner" });
  assert.deepEqual(final.finalized, { blockNumber: "10", blockHash: "winner" });
  assert.deepEqual(final.inclusion, {
    blockNumber: "10",
    blockHash: "winner",
    transactionHash: "second",
  });
  assert.deepEqual(registrationStatus(final, replacement, { number: 12n, hash: "tip" }), final);
  for (const conflict of [null, event]) {
    assert.throws(
      () => registrationStatus(final, conflict, early),
      /finalized registry inclusion changed/,
    );
  }
});

test("reuse another submitter's registration without a local transaction or nonce", async () => {
  const checkpoint = { id: "registered" };
  const task = { checkpoint };
  assert.equal(await reconcileRegistration(task, { registered: () => true }), checkpoint);
  assert.equal(await reconcileRegistration(task, { registered: () => false }), null);
});

test("pending facts and outstanding signatures drive the budget and window alerts", () => {
  const now = beaconRootWindowSlots * 2n;
  const task = {
    raw: "0x1234",
    checkpoint: { id: "checkpoint" },
    observedAt: "16",
    maxFeeWei: "11",
  };
  const state = {
    demands: [
      { requestedAt: String(now - 16n), batchCommitment: "batch", checkpointID: "checkpoint" },
    ],
    attempts: [task],
    registered: new Set(),
    timestamp: now,
    balance: 10n,
    slotSeconds: 2n,
    warningSlots: 8n,
  };
  assert.deepEqual(registrationBacklog(state), {
    pending: ["batch"],
    oldestWaitSlots: "8",
    alerts: [
      "registration backlog",
      "insufficient registration balance: checkpoint",
      "registration window closing: checkpoint",
    ],
  });
  state.registered.add("checkpoint");
  assert.deepEqual(registrationBacklog(state), { pending: [], oldestWaitSlots: "0", alerts: [] });
});

test("an independent history reader must observe registration before use", async (t) => {
  const contract = { address: "registry" };
  // The proof reader can lose sight of an inclusion after the first
  // registration check, while fetching the history branch.
  const versions = [2, 0, 2];
  const reader = {
    readContract: async (call) => {
      assert.deepEqual(call, {
        ...contract,
        functionName: "checkpointVersions",
        args: ["checkpoint"],
      });
      return versions.shift();
    },
  };
  assert.equal(await waitForRegistration(reader, contract, "checkpoint", 2), 2);
  assert.equal(await waitForRegistration(reader, contract, "checkpoint", 2), 2);
  assert.deepEqual(versions, []);

  await assert.rejects(
    waitForRegistration({ readContract: () => 2 }, contract, "old", 1),
    /registered History version mismatch/,
  );
  const now = t.mock.method(Date, "now");
  now.mock.mockImplementationOnce(() => 0);
  now.mock.mockImplementationOnce(() => 120_000);
  await assert.rejects(
    waitForRegistration({ readContract: () => 0 }, contract, "absent", 1),
    /checkpoint unavailable on history reader: absent/,
  );
});

test("a repeated finalized scan preserves work and a precise evidence result is required", () => {
  const identity = {
    acceptedID: "accepted",
    blockID: "block",
    height: "9007199254740993",
    transactionHash: "tx",
  };
  const demand = acceptedDemand(null, identity);
  demand.checkpoint = { id: "checkpoint" };
  assert.equal(acceptedDemand(demand, identity), demand);
  assert.throws(
    () => acceptedDemand(demand, { ...identity, transactionHash: "other" }),
    /finalized acceptance changed/,
  );
  const result = {
    acceptedID: "accepted",
    checkpoint: "checkpoint",
    verified: { H: 9007199254740993n, BlockID: "block" },
  };
  verifyDemandResult(demand, result);
  for (const wrong of [
    { ...result, acceptedID: "other" },
    { ...result, checkpoint: "other" },
    { ...result, verified: { ...result.verified, H: 9007199254740992n } },
    { ...result, verified: { ...result.verified, BlockID: "other" } },
  ]) {
    assert.throws(() => verifyDemandResult(demand, wrong));
  }
  const backlog = {
    demands: [{ ...demand, requestedAt: "0" }],
    attempts: [],
    registered: new Set(["checkpoint"]),
    balance: 1n,
    timestamp: 16n,
    slotSeconds: 2n,
    warningSlots: 8n,
  };
  assert.deepEqual(registrationBacklog(backlog).pending, ["accepted"]);
  backlog.demands[0].completed = { checkpoint: "verified", height: "2" };
  assert.deepEqual(registrationBacklog(backlog).pending, []);
});

test("a crash between a finalized event and its scan cursor resumes the same AcceptedID", async (t) => {
  const dir = mkdtempSync(join(tmpdir(), "metis-accepted-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const route = {
    genesisHash: "genesis",
    network: "metis",
    registry: "registry",
    address: "settlement",
    fromBlock: 1,
    instance: "instance",
  };
  const finalized = { number: 4n, hash: "final" };
  const event = {
    blockNumber: 2n,
    blockHash: "canonical",
    transactionHash: "tx",
    args: { acceptedID: "id", end: 17n, post: { consensusBlockID: "metis" } },
  };
  const other = {
    ...event,
    blockNumber: 3n,
    blockHash: "second",
    args: { ...event.args, acceptedID: "second" },
  };
  let failOnSecond = true;
  const reader = {
    getContractEvents: async () => [event, other],
    getBlock: async ({ blockNumber }) => {
      if (blockNumber === finalized.number) return finalized;
      if (failOnSecond && blockNumber === 3n) throw Error("interrupted");
      return {
        number: blockNumber,
        hash: blockNumber === 2n ? "canonical" : "second",
        timestamp: 10n,
      };
    },
  };
  await assert.rejects(discoverAcceptedDemands(dir, reader, finalized, {}, route), /interrupted/);
  const file = join(dir, "accepted-id.json"),
    first = readTask(file);
  assert.equal(first.blockID, "metis");
  assert.equal(readTask(join(dir, "acceptedscan-genesis-settlement.json")), null);
  saveTask(file, { ...first, checkpoint: { id: "registered" } });
  failOnSecond = false;
  await discoverAcceptedDemands(dir, reader, finalized, {}, route);
  assert.equal(readTask(file).checkpoint.id, "registered");
  assert.equal(readTask(join(dir, "accepted-second.json")).acceptedID, "second");
  assert.equal(readTask(join(dir, "acceptedscan-genesis-settlement.json")).hash, "final");
  await discoverAcceptedDemands(
    dir,
    {
      ...reader,
      getContractEvents() {
        throw Error("rescan");
      },
    },
    finalized,
    {},
    route,
  );
});

test("one-shot discovery keeps a lagging checkpoint pending and detects only verified conflicts", async (t) => {
  const dir = mkdtempSync(join(tmpdir(), "metis-demand-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const route = {
    genesisHash: "eth",
    network: "metis",
    registry: "registry",
    address: "settlement",
    instance: "one",
  };
  const files = ["1", "2"].map((digit) => {
    const acceptedID = "0x" + digit.repeat(64);
    const file = "accepted-" + acceptedID + ".json";
    saveTask(join(dir, file), {
      acceptedID,
      network: "eth",
      metisNetwork: "metis",
      registry: "registry",
      settlement: "settlement",
      instance: "one",
      height: "10",
    });
    return file;
  });
  const pending = await collectAcceptedDemands(
    dir,
    route,
    async (path) => path === join(dir, files[1]),
  );
  assert.deepEqual([...pending], [[files[0], null]]);
  await assert.rejects(
    collectAcceptedDemands(dir, route, async () => true),
    /conflicting verified Accepted records at H10/,
  );
  assert.deepEqual(
    readTask(join(dir, "conflict-metis-one-10.json")),
    files.map((name) => readTask(join(dir, name)).acceptedID),
  );
});

test("checkpoint identity uses the registered version, independently of deployment and Beacon parameters", () => {
  const { CheckpointID: id, ...registration } = readTask(
    new URL("../../spec/testvectors/da/history-checkpoint.json", import.meta.url),
  );
  const route = {
    genesisHash: registration.Network,
    historyInstance: registration.Instance,
    historyVersion: 2,
  };
  const approved = {
    genesis: registration.Network,
    preset: "mainnet",
  };
  const cp = { id, registration };
  assert.equal(historyCheckpointID(registration), id);
  const rules = checkHistoryCheckpoint(cp, route, approved);
  assert.equal(rules.version, 1);
  assert.equal(rules.slotsPerEpoch, 32);
  assert.throws(
    () => checkHistoryCheckpoint(cp, route, { ...approved, gloasEpoch: "6" }),
    /Unsupported fork setting/,
  );
  const reported = { ...registration, SlotsPerEpoch: 8 };
  assert.deepEqual(checkHistoryCheckpoint({ id, registration: reported }, route, approved), rules);
  for (const version of [0, 2]) {
    const next = { ...registration, HistoryVersion: version };
    const nextID = historyCheckpointID(next);
    assert.notEqual(nextID, id);
    assert.throws(
      () => checkHistoryCheckpoint({ id, registration: next }, route, approved),
      /checkpoint preimage/,
    );
    assert.throws(
      () => checkHistoryCheckpoint({ id: nextID, registration: next }, route, approved),
      /unapproved History/,
    );
  }
  assert.throws(
    () => checkHistoryCheckpoint(cp, { ...route, historyInstance: id }, approved),
    /Registry instance/,
  );
  assert.throws(
    () => checkHistoryCheckpoint(cp, route, { ...approved, genesis: id }),
    /Ethereum genesis/,
  );
});
