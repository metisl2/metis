import {
  batchCommitment,
  replayCommitment,
  rangePublicationCommitment,
} from "@metisl2/sdk/settlement";
import { batchID, encodeManifest, packedManifest } from "./manifest.mjs";
import { beaconPreset } from "../l1/preset.mjs";
// Pin a native replay result on the isolated development verifier, then submit as the separate Prover.
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import { blobHashRoot } from "./blob-coverage.mjs";
import { verifyRangeHistory } from "./range-history.mjs";
import { saveTask } from "../genesis/registration-task.mjs";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { join } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  encodeFunctionData,
  encodeAbiParameters,
  http,
  keccak256,
  parseAbiParameters,
  parseEventLogs,
  stringToHex,
  size,
} from "viem";
import { mnemonicToAccount } from "viem/accounts";
import { parseArgs } from "node:util";
const {
  positionals: [work, name, fork = name],
  values: { resume, "proof-config-hash": selectedConfig },
} = parseArgs({
  allowPositionals: true,
  options: { resume: { type: "boolean" }, "proof-config-hash": { type: "string" } },
});
const json = (p) => parseProtocolJSON(readFileSync(p));
const load = (p) => json(join(work, p));
const { el0 } = json(process.env.METIS_L1_SOURCES ?? join(work, "sources.json"));
const route = load("route.json");
const chain = defineChain({
  id: 754157,
  name: "Settlement development",
  nativeCurrency: { name: "ETH", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [el0] } },
});
const reader = createPublicClient({ chain, transport: http(el0) });
const wallet = createWalletClient({ chain, transport: http(el0) });
const account = (i) =>
  mnemonicToAccount("test test test test test test test test test test test junk", {
    addressIndex: i,
  });
const abi = (n) => json("contracts/out/" + n + ".sol/" + n + ".json").abi;
const settlement = { address: route.address, abi: abi("L1Settlement") };
const inputs = load(name + ".inputs.json");
const { Target, Prepared, Parent, Post, ParentOutbox, PostOutbox } = inputs;
const m = Prepared[0].Manifest;
const last = Prepared.at(-1).Manifest;
const batches = Prepared.map(({ ID }) => ID);
const bitmaps = Prepared.map(({ ID, Manifest, BlobVersionedHashes }, i) => {
  assert.equal(batchID(encodeManifest(Manifest)), ID);
  assert.equal(Manifest.networkInstanceId, route.network);
  assert.equal(blobHashRoot(BlobVersionedHashes), Manifest.blobHashesRoot);
  if (i !== 0) {
    const prev = Prepared[i - 1].Manifest;
    assert.equal(BigInt(Manifest.startHeight), BigInt(prev.endHeight) + 1n);
    assert.equal(Manifest.parentBlockId, prev.lastBlockId);
    assert.ok(Manifest.startExecutionTime >= prev.endExecutionTime);
  }
  return (1n << BigInt(BlobVersionedHashes.length)) - 1n;
});
const range = packedManifest({
  ...m,
  endHeight: last.endHeight,
  endExecutionTime: last.endExecutionTime,
}).range;
assert.equal(inputs.Range, range);
assert.equal(inputs.BatchCommitment, batchCommitment(batches));
assert.equal(
  inputs.ReplayCommitment,
  replayCommitment(Prepared.map((p) => p.Manifest.replayCommitment)),
);
assert.equal(inputs.RangePublicationCommitment, rangePublicationCommitment(range, bitmaps));
const blobCount = Prepared.reduce((sum, p) => sum + p.BlobVersionedHashes.length, 0);
// Recompute the Blob commitments and decode the actual bytes independently
// of the exporter. The local fixture below only substitutes for a proof.
const verified = JSON.parse(
  execFileSync(
    "cargo",
    [
      "run",
      "--locked",
      "--quiet",
      "-p",
      "metis-da-blob",
      "--bin",
      "verify-da",
      "--",
      join(work, name + ".inputs.json"),
      join(work, name + ".blobs"),
    ],
    { encoding: "utf8" },
  ),
);
assert.deepEqual(verified, {
  network: route.network,
  batches,
  range,
  blobCount,
  batchCommitment: inputs.BatchCommitment,
  replayCommitment: inputs.ReplayCommitment,
  rangePublicationCommitment: inputs.RangePublicationCommitment,
});
assert.equal(Parent.BlockID, m.parentBlockId);
assert.equal(Post.BlockID, last.lastBlockId);
assert.equal(Target.Instance, route.instance);
assert.equal(m.networkInstanceId, route.network);
assert.equal(Target.Address.toLowerCase(), route.address.toLowerCase());
assert.equal(Target.GenesisHash, route.genesisHash);
assert.equal(Number(Target.ChainID), chain.id);
const anchor = (h, outbox) => ({
  consensusHeight: BigInt(h.H),
  consensusBlockID: h.BlockID,
  consensusStateRoot: h.ConsensusRoot,
  executionHeight: BigInt(h.E),
  executionBlockHash: h.ExecutionHash,
  executionStateRoot: h.ExecutionRoot,
  outbox: { ...outbox, count: BigInt(outbox.count) },
});
const read = (functionName, args = []) =>
  reader.readContract({ ...settlement, functionName, args });
const registration = load(
  resume ? name + ".checkpoint.json" : "window/settlement-" + fork + ".json",
);
await verifyRangeHistory(work, name, inputs.Facts, registration);
const checkpoint = registration.id;
const domain = (s) => keccak256(stringToHex(s));
// Use the historical version selected by both real endpoints. The contract reconstructs the
// same 896 bytes internally, independently of the caller and of the current L1 timestamp.
const version = await read("versionAt", [m.startExecutionTime]);
assert.equal(version, await read("versionAt", [last.endExecutionTime]));
const registeredHistoryVersion = await reader.readContract({
  address: route.registry,
  abi: abi("HistoryRegistry"),
  functionName: "checkpointVersions",
  args: [checkpoint],
});
assert.equal(registeredHistoryVersion, registration.registration.HistoryVersion);
const previous = resume
  ? await reader.getContractEvents({
      ...settlement,
      eventName: "RangeAccepted",
      args: { batchCommitment: inputs.BatchCommitment },
      fromBlock: BigInt(route.fromBlock),
      strict: true,
    })
  : [];
assert(previous.length <= 1);
// A restart after inclusion must recover the actual historical key even if
// governance has since disabled it. New proofs always need a live approval.
const proofConfigHash =
  previous[0]?.args.proofConfigHash ??
  selectedConfig ??
  load("settlement-deployment/plan.json").config.proofConfigHash;
const [verifier, protocolVersion, historyVersion, enabled] = await read("proofConfigs", [
  proofConfigHash,
]);
assert.equal(protocolVersion, version);
assert.equal(historyVersion, registeredHistoryVersion);
if (!previous.length) assert.equal(enabled, true);
for (const [index, id] of batches.entries())
  assert.equal(await read("publishedBitmap", [id]), bitmaps[index]);
const scheduleCommitment = await read("scheduleCommitments", [version]);
const values = {
  network: m.networkInstanceId,
  instance: route.instance,
  proofConfigHash,
  scheduleCommitment,
  batchCommitment: inputs.BatchCommitment,
  replayCommitment: inputs.ReplayCommitment,
  rangePublicationCommitment: inputs.RangePublicationCommitment,
  historyCheckpointID: checkpoint,
  parent: anchor(Parent, ParentOutbox),
  post: anchor(Post, PostOutbox),
};
if (!previous.length) assert.deepEqual(await read("currentAnchor"), values.parent);
const types = settlement.abi.find((v) => v.name === "acceptRange").inputs;
const postType = types[1].components.find((c) => c.name === "post");
const valuesType = {
  type: "tuple",
  components: [
    ...[
      "network",
      "instance",
      "proofConfigHash",
      "scheduleCommitment",
      "batchCommitment",
      "replayCommitment",
      "rangePublicationCommitment",
      "historyCheckpointID",
    ].map((name) => ({ type: "bytes32", name })),
    { ...postType, name: "parent" },
    postType,
  ],
};
const publicValues = encodeAbiParameters([valuesType], [values]);
assert.equal(size(publicValues), 896);
const proof = keccak256(publicValues);
async function send(contract, signer, functionName, args) {
  const hash = await wallet.writeContract({
    ...contract,
    account: account(signer),
    functionName,
    args,
  });
  const receipt = await reader.waitForTransactionReceipt({
    hash,
    pollingInterval: 500,
    timeout: 120000,
  });
  assert.equal(receipt.status, "success");
  return receipt;
}
if (!previous.length)
  await send({ address: verifier, abi: abi("DevelopmentProofFixtures") }, 0, "pin", [
    publicValues,
    proof,
  ]);
const claim = {
  batches,
  range,
  replayCommitment: inputs.ReplayCommitment,
  historyCheckpointID: checkpoint,
  post: values.post,
};
const args = [proofConfigHash, claim, proof];
const receipt = previous.length
  ? await reader.getTransactionReceipt({ hash: previous[0].transactionHash })
  : await send(settlement, 1, "acceptRange", args);
const [acceptance] = parseEventLogs({
  abi: settlement.abi,
  eventName: "RangeAccepted",
  logs: receipt.logs.filter((log) => log.address.toLowerCase() === route.address.toLowerCase()),
  strict: true,
});
assert.deepEqual(acceptance.args.parent, values.parent);
assert.deepEqual(acceptance.args.post, values.post);
const included = await reader.getTransaction({ hash: receipt.transactionHash });
assert.equal(
  included.input,
  encodeFunctionData({ abi: settlement.abi, functionName: "acceptRange", args }),
);
assert.equal(size(included.input), 4 + 32 * (19 + batches.length + Math.ceil(size(proof) / 32)));
assert.deepEqual(acceptance.args.batches, batches);
assert.equal(acceptance.args.batchCommitment, inputs.BatchCommitment);
assert.equal(acceptance.args.start, BigInt(m.startHeight));
assert.equal(acceptance.args.end, BigInt(last.endHeight));
for (const part of Prepared.slice(0, -1)) {
  await assert.rejects(read("readAcceptedRecord", [part.Manifest.endHeight]), /InvalidRange/);
}
const [record, id] = await read("readAcceptedRecord", [last.endHeight]);
assert.deepEqual(record.postAnchor, values.post);
assert.equal(record.proofConfigHash, proofConfigHash);
assert.equal(acceptance.args.proofConfigHash, proofConfigHash);
assert.equal(record.batchCommitment, inputs.BatchCommitment);
const acceptedID = keccak256(
  encodeAbiParameters(
    [...parseAbiParameters("bytes32,bytes32,bytes32,bytes32,bytes32"), postType],
    [
      domain("METIS_ACCEPTED_V1"),
      values.network,
      values.instance,
      inputs.BatchCommitment,
      record.proofConfigHash,
      values.post,
    ],
  ),
);
assert.equal(id, acceptedID);
assert.equal(acceptance.args.acceptedID, acceptedID);
const block = await reader.getBlock({ blockHash: receipt.blockHash });
const authority = load("source/authority.json");
const slot =
  (block.timestamp - BigInt(authority.beaconGenesis.genesis_time)) / BigInt(authority.slotSeconds);
assert.equal(
  slot >= BigInt(beaconPreset(authority.preset).slotsPerEpoch) * BigInt(authority.gloasEpoch),
  fork === "gloas",
);
saveTask(
  join(work, name + ".accepted.json"),
  {
    acceptedID,
    proofConfigHash,
    publicValues,
    proof,
    checkpoint,
    historyCheckpoint: registration.registration,
    registeredHistoryVersion,
    blockHash: block.hash,
    transactionHash: receipt.transactionHash,
    nonce: included.nonce,
    calldataBytes: size(included.input),
    proofBytes: size(proof),
    gasUsed: receipt.gasUsed,
    blockGasLimit: block.gasLimit,
    batches,
    blobCount,
    range,
    batchCommitment: inputs.BatchCommitment,
    replayCommitment: inputs.ReplayCommitment,
    rangePublicationCommitment: inputs.RangePublicationCommitment,
    slot: String(slot),
    height: last.endHeight,
  },
  stringifyProtocolJSON,
);
