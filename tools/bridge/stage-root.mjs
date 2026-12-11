// Freeze an active, sealed or closed Outbox epoch under an authenticated Accepted record.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  closeSync,
  fsyncSync,
  linkSync,
  mkdirSync,
  openSync,
  readFileSync,
  unlinkSync,
  writeFileSync,
} from "node:fs";
import { dirname, join, resolve } from "node:path";
import { createPublicClient, http, hexToBytes, zeroHash } from "viem";
import { bridgeTreeSlot } from "@metisl2/sdk/bridge";
import { verifyOutboxOpening, outboxRootSlot } from "@metisl2/sdk/outbox-opening";
import { staticRootObjects } from "@metisl2/sdk/static-execution";
import { checkpointRecoveryCommand, goCommand } from "../go-command.mjs";
import { saveTask } from "../genesis/registration-task.mjs";
import { finalityValues } from "../da/accepted.mjs";
import { parseProtocolJSON } from "../da/protocol-json.mjs";
const [work, name, checkpoint, stage, manifest, instanceID, epochArgument, l2RPC, archiveRPC] =
  process.argv.slice(2);
if (!manifest)
  throw Error(
    "usage: stage-root.mjs WORK RANGE CHECKPOINT STAGE MANIFEST [INSTANCE EPOCH L2_RPC ARCHIVE_RPC]",
  );
const load = (p) => parseProtocolJSON(readFileSync(join(work, p)));
const abi = (name) =>
  JSON.parse(readFileSync("contracts/out/" + name + ".sol/" + name + ".json")).abi;
const route = load("route.json"),
  bridge = load("bridge.json"),
  auth = load("source/authority.json");
const acceptedID = /^0x[0-9a-f]{64}$/.test(name) ? name : load(name + ".accepted.json").acceptedID;
const evidenceDir = join(work, "accepted-finality");
const prefix = join(evidenceDir, acceptedID + "." + checkpoint);
const verified = parseProtocolJSON(
  execFileSync(
    ...checkpointRecoveryCommand([
      "verify-accepted",
      "--registration",
      join(evidenceDir, checkpoint + ".registration.json"),
      "--checkpoint-id",
      checkpoint,
      "--preset",
      auth.preset ?? "mainnet",
      "--gloas-epoch",
      String(auth.gloasEpoch),
      "--route",
      join(work, "route.json"),
      "--accepted-id",
      acceptedID,
      "--accepted-evidence",
      prefix + ".evidence.json",
    ]),
  ),
);
const height = verified.H;
const l1 = createPublicClient({ transport: http(route.execution) });
const read = (address, contract, functionName, args) =>
  l1.readContract({ address, abi: abi(contract), functionName, args });
const registered = parseProtocolJSON(
  execFileSync(
    ...goCommand(process.env.METIS_EXECUTOR_BIN, "./cmd/metis-executor", [
      "proof",
      "verify-registration",
      "--work",
      work,
      "--checkpoint-id",
      checkpoint,
    ]),
  ),
);
assert.equal(registered.Checkpoint, checkpoint);
const [record, id] = await read(route.address, "L1Settlement", "readAcceptedRecord", [
  BigInt(height),
]);
assert.equal(id, acceptedID);
const post = record.postAnchor;
assert.deepEqual(
  [
    post.consensusHeight,
    post.consensusBlockID,
    post.consensusStateRoot,
    post.executionHeight,
    post.executionBlockHash,
    post.executionStateRoot,
  ],
  [
    BigInt(verified.H),
    verified.BlockID,
    verified.ConsensusRoot,
    BigInt(verified.E),
    verified.ExecutionHash,
    verified.ExecutionRoot,
  ],
);
const current = post.outbox;
assert.deepEqual(
  { ...current, count: String(current.count) },
  { ...verified.Outbox, count: String(verified.Outbox.count) },
);
assert(current.present);
const instances = bridge.outboxInstances.m2e;
const instance = instances.find((x) =>
  instanceID ? x.id === instanceID : x.domain === current.identity,
);
assert(instance, "unapproved Outbox");
const genesis = load("source/manifest.json").GenericBridge;
const capacity = BigInt(
  instance.id === genesis.L2OutboxInstance
    ? genesis.EpochCapacity
    : genesis.L2Transition.SuccessorCapacity,
);
const active = current.identity === instance.domain;
if (!active) {
  assert.equal(instances[0].domain, instance.domain);
  assert.equal(instances[1]?.domain, current.identity);
  assert(post.executionHeight >= BigInt(genesis.L2Transition.ActivationBlock));
}
const opening = {
  height: BigInt(height),
  acceptedID,
  outboxAccount: [],
  tree: { count: [], root: [] },
};
let count = current.count,
  root = current.root;
const l2 = l2RPC ? createPublicClient({ transport: http(l2RPC) }) : undefined;
const target = await read(bridge.l1Dispatcher, "L1BridgeDispatcher", "outbox", []);
const fixed = { blockHash: post.executionBlockHash, requireCanonical: true };
const archive = archiveRPC ? createPublicClient({ transport: http(archiveRPC) }) : undefined;
const proofAt = async (slots) => {
  const request = { method: "eth_getProof", params: [target, slots, fixed] };
  if (l2) {
    try {
      return await l2.request(request);
    } catch (error) {
      if (!archive) throw error;
    }
  }
  assert(archive, "historical Outbox opening requires L2_RPC or ARCHIVE_RPC");
  return archive.request(request);
};
const countSlot = bridgeTreeSlot(instance.domain);
if (!active) {
  const raw = await proofAt([countSlot]);
  count = BigInt.asUintN(64, BigInt(raw.storageProof[0].value) >> 64n);
}
assert(count > 0n, "empty Outbox");
const last = (count - 1n) / capacity;
const epoch = epochArgument === undefined ? last : BigInt(epochArgument);
assert(epoch >= 0n && epoch <= last);
const sealed = epoch < last;
const epochCount = sealed ? capacity : count - epoch * capacity;
if (!active || sealed) {
  const rootSlot = outboxRootSlot(instance.domain, epoch, sealed);
  const raw = await proofAt([countSlot, rootSlot]);
  const field = (key) => raw.storageProof.find((x) => BigInt(x.key) === BigInt(key));
  opening.outboxAccount = raw.accountProof;
  opening.tree = { count: field(countSlot).proof, root: field(rootSlot).proof };
  root = "0x" + BigInt(field(rootSlot).value).toString(16).padStart(64, "0");
}
assert(root !== zeroHash);
const identity = {
  sourceDomain: instance.domain,
  outboxInstanceId: instance.id,
  commitmentVersion: 1,
  epochCapacity: capacity,
  epoch,
  epochStartNonce: epoch * capacity,
  epochCount,
  rootGlobalCount: epoch * capacity + epochCount,
  root,
};
if (!active || sealed)
  await verifyOutboxOpening(
    post.executionStateRoot,
    target,
    await read(bridge.l1Dispatcher, "L1BridgeDispatcher", "outboxCodeHash", []),
    identity,
    opening.outboxAccount,
    opening.tree.count,
    opening.tree.root,
  );
const result = parseProtocolJSON(readFileSync(prefix + ".result.json"));
assert.equal(result.publicValues, finalityValues(route, checkpoint, acceptedID));
assert.equal(
  await read(route.finalityVerifier, "IProofVerifier", "verify", [
    result.publicValues,
    result.proof,
  ]),
  true,
);
const staged = staticRootObjects(
  identity,
  opening,
  [record.batchID, record.settlementProfileID, post],
  { checkpoint, publicValues: result.publicValues, proof: result.proof },
);
for (const [key, raw] of Object.entries(staged.objects)) {
  const path = join(stage, key);
  mkdirSync(dirname(path), { recursive: true });
  const temp = path + "." + process.pid + ".tmp";
  writeFileSync(temp, hexToBytes(raw), { flush: true });
  try {
    linkSync(temp, path);
  } catch (e) {
    if (e.code !== "EEXIST") throw e;
    assert.equal(readFileSync(path).toString("hex"), raw.slice(2), "immutable object conflict");
  } finally {
    unlinkSync(temp);
  }
  const dir = openSync(dirname(path), "r");
  try {
    fsyncSync(dir);
  } finally {
    closeSync(dir);
  }
}
saveTask(manifest, staged.manifest);
const inbox = process.env.METIS_EXECUTOR_INBOX;
if (inbox) {
  mkdirSync(inbox, { recursive: true });
  saveTask(join(inbox, staged.manifest.rootRef + ".json"), {
    manifest: staged.manifest,
    height: String(height),
    stage: resolve(stage),
    finalEpoch: sealed || !active || identity.epochCount === capacity,
  });
}
