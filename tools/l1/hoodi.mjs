// Explicit read-only field gate. The operator supplies the trust root and
// existing registrations. No wallet, transaction submission or deployment.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { pipeline } from "node:stream/promises";
import { createWriteStream, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import {
  createPublicClient,
  http,
  decodeFunctionData,
  isHash,
  isAddress,
  keccak256,
  concatHex,
  zeroHash,
  parseEventLogs,
} from "viem";
import { historyCheckpointID, checkpointRuleFlags, historyRules } from "../genesis/checkpoint.mjs";
import { checkpointRecoveryCommand } from "../go-command.mjs";
import { historicalBoundary, beaconPreset } from "./preset.mjs";

const [config, output] = process.argv.slice(2);
assert(config && output, "usage: node tools/l1/hoodi.mjs INPUT.json NEW_EVIDENCE_DIR");
const read = (path) => JSON.parse(readFileSync(path));
const { sources, ...request } = read(config);
const { bn0, el0, bn1, el1 } = sources;
const { checkpoint, registry, registryCodeHash, historyInstance, targetSlot, recent, historical } =
  request;
for (const hash of [checkpoint, registryCodeHash, historyInstance, recent, historical])
  assert(isHash(hash) && hash !== zeroHash);
assert(isAddress(registry) && Number.isSafeInteger(targetSlot));
assert.notEqual(recent, historical);
const { gloasEpoch, forkVersion, ...profile } = read("spec/protocol/hoodi.json");
assert(targetSlot > gloasEpoch * beaconPreset(profile.preset).slotsPerEpoch);
const authority = { ...profile, lightClient: { Checkpoint: checkpoint, ForkVersion: forkVersion } };
const file = (name) => join(output, name);
const save = (name, data) =>
  writeFileSync(file(name + ".json"), JSON.stringify(data, null, 2) + "\n");
mkdirSync(output);
save("authority", authority);
save("request", request);
execFileSync(
  process.execPath,
  [
    "tools/genesis/capture.mjs",
    file("authority.json"),
    bn0,
    el0,
    bn1,
    el1,
    file("evidence.json"),
    file("reference.json"),
  ],
  { stdio: "inherit" },
);
const evidence = read(file("evidence.json"));
assert(
  evidence.updates.length > 0,
  "supply a post-upgrade checkpoint from an earlier committee period",
);
const pin = { blockHash: evidence.header.hash, requireCanonical: true };
const { abi } = read("contracts/out/HistoryRegistry.sol/HistoryRegistry.json");
const clients = [el0, el1].map((url) => createPublicClient({ transport: http(url) }));
const facts = {};
for (const [index, client] of clients.entries()) {
  for (const name of ["recent", "historical"]) {
    const hash = request[name];
    const receipt = await client.request({ method: "eth_getTransactionReceipt", params: [hash] });
    assert.equal(receipt.status, "0x1");
    save(name + "-receipt-" + index, receipt);
    assert.equal(receipt.to.toLowerCase(), registry.toLowerCase());
    assert(BigInt(receipt.blockNumber) <= BigInt(evidence.header.number));
    const tx = await client.getTransaction({ hash });
    assert.equal(tx.hash, hash);
    assert.equal(receipt.transactionHash, hash);
    assert.equal(tx.to.toLowerCase(), registry.toLowerCase());
    assert.equal(tx.blockHash, receipt.blockHash);
    assert.equal(
      decodeFunctionData({ abi, data: tx.input }).functionName,
      "registerFinalizedCheckpoint",
    );
    const logs = parseEventLogs({
      abi,
      eventName: "CheckpointRegistered",
      logs: receipt.logs.filter((l) => l.address.toLowerCase() === registry.toLowerCase()),
    });
    assert.equal(logs.length, 1);
    const { id, epoch, slot, blockRoot, stateRoot, historyVersion } = logs[0].args;
    assert.equal(historyVersion, 1);
    assert(
      slot > BigInt(targetSlot) && slot <= BigInt(evidence.light.data.finalized_header.beacon.slot),
    );
    const reg = {
      Network: profile.genesis,
      Instance: historyInstance,
      Epoch: Number(epoch),
      Slot: Number(slot),
      BlockRoot: blockRoot,
      StateRoot: stateRoot,
      HistoryVersion: historyVersion,
    };
    assert.equal(historyCheckpointID(reg), id);
    const boundary = historicalBoundary(profile.preset, slot, targetSlot);
    assert.equal(boundary !== null, name === "historical");
    // Re-execute the exact registration against its original EIP-4788 ring.
    // HistoryRegistry verifies the finalized branch even for a repeated ID.
    const result = await client.request({
      method: "eth_call",
      params: [
        { to: registry, data: tx.input },
        { blockHash: receipt.blockHash, requireCanonical: true },
      ],
    });
    assert.equal(result, id);
    const proof = await client.request({
      method: "eth_getProof",
      params: [registry, [keccak256(concatHex([id, zeroHash]))], pin],
    });
    save(name + "-proof-" + index, proof);
    const entry = {
      id,
      registration: reg,
      transaction: hash,
      block: receipt.blockHash,
      input: tx.input,
    };
    if (index === 0) facts[name] = entry;
    else assert.deepEqual(entry, facts[name]);
  }
}
assert.notEqual(facts.recent.id, facts.historical.id);
save("registrations", facts);
async function download(path, dest) {
  const res = await fetch(bn0 + path, { headers: { accept: "application/octet-stream" } });
  assert(res.ok, path + " " + res.status);
  await pipeline(res.body, createWriteStream(file(dest)));
}
const blockPath = "/eth/v2/beacon/blocks/" + targetSlot;
const targets = await Promise.all(
  [bn0, bn1].map(async (bn) => {
    const response = await fetch(bn + "/eth/v1/beacon/headers/" + targetSlot);
    assert(response.ok);
    const value = await response.json();
    assert(value.finalized && value.execution_optimistic === false && value.data.canonical);
    assert.equal(Number(value.data.header.message.slot), targetSlot);
    return value.data.root;
  }),
);
assert.equal(targets[0], targets[1]);
const targetRoot = targets[0];
assert(isHash(targetRoot));
await download(blockPath, "target.block.ssz");
const target = await (await fetch(bn0 + blockPath)).json();
assert(target.finalized && !target.execution_optimistic && target.version === "gloas");
const executionHash =
  target.data.message.body.signed_execution_payload_bid.message.parent_block_hash;
const header = await clients[0].request({
  method: "eth_getBlockByHash",
  params: [executionHash, false],
});
assert.equal(header.hash, executionHash);
for (const client of clients)
  assert.equal((await client.getBlock({ blockNumber: BigInt(header.number) })).hash, executionHash);
save("target.execution", header);
const rules = historyRules(authority, profile.genesis, 1);
for (const [name, { id, registration: r }] of Object.entries(facts)) {
  save(name + "-registration", r);
  const args = [
    "--registration",
    file(name + "-registration.json"),
    "--checkpoint-id",
    id,
    ...checkpointRuleFlags(rules),
  ];
  const run = (op, ...flags) =>
    execFileSync(...checkpointRecoveryCommand([op, ...args, ...flags]), { encoding: "utf8" });
  await download("/eth/v2/debug/beacon/states/" + r.Slot, name + ".state.ssz");
  const extra = [];
  const end = historicalBoundary(profile.preset, r.Slot, targetSlot);
  if (end !== null) {
    await download("/eth/v2/debug/beacon/states/" + end, "period.state.ssz");
    extra.push("--period", file("period.state.ssz"));
  }
  const proof = file(name + "-opening.json");
  writeFileSync(
    proof,
    run(
      "build",
      "--expected-block-root",
      targetRoot,
      "--slot",
      String(targetSlot),
      "--state",
      file(name + ".state.ssz"),
      "--block",
      file("target.block.ssz"),
      "--execution",
      file("target.execution.json"),
      ...extra,
    ),
  );
  assert.equal(run("verify", proof).trim(), BigInt(header.number) + " " + executionHash);
}
// Both runners can exit successfully when a filter matches zero tests.
const options = {
  encoding: "utf8",
  stdio: ["ignore", "pipe", "inherit"],
  env: { ...process.env, METIS_HOODI_EVIDENCE: resolve(output) },
};
const go = execFileSync(
  "go",
  ["test", "-v", "-count=1", "./l1source/checkpoint", "-run", "^TestHoodiRegistry$"],
  options,
);
assert.match(go, /^--- PASS: TestHoodiRegistry /m);
const rust = execFileSync(
  "cargo",
  [
    "test",
    "--locked",
    "-p",
    "metis-protocol",
    "--lib",
    "--",
    "--ignored",
    "--exact",
    "l1::history::tests::hoodi_history",
  ],
  options,
);
assert.match(rust, /^test l1::history::tests::hoodi_history \.\.\. ok$/m);
writeFileSync(file("verification.log"), go + rust);
save("result", {
  targetSlot,
  targetRoot,
  executionHash,
  recentID: facts.recent.id,
  historicalID: facts.historical.id,
});
