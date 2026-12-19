// Export the Fulu H1–H2 fixture only after finalized replay has authenticated the two ranges.
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { decodeEventLog, decodeFunctionData, keccak256, size, sliceHex, toHex } from "viem";
import { checkHistoryCheckpoint } from "../genesis/checkpoint.mjs";
import { batchID, encodeManifest, packedManifest } from "./manifest.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";

const work = process.argv[2];
const read = (file) => readFileSync(join(work, file));
const json = (file) => parseProtocolJSON(read(file));
const abi = JSON.parse(readFileSync("contracts/out/L1Settlement.sol/L1Settlement.json")).abi;
const evidence = "publication-evidence-gloas/";
const { Ranges } = json(evidence + "publications.json");
const recovered = json("recovered.json");
assert.equal(recovered.VerifiedThrough, 5);
assert.equal(recovered.TargetAcceptedID, json("gloas.accepted.json").acceptedID);
assert.equal(Ranges.length, 2);

function transaction(log) {
  const block = json(evidence + BigInt(log.blockNumber) + ".block.json");
  const index = Number(BigInt(log.transactionIndex));
  const tx = block.Transactions[index];
  const receipt = block.Receipts[index];
  assert.equal(tx.hash, log.transactionHash);
  assert.equal(receipt.transactionHash, tx.hash);
  assert.equal(receipt.status, "0x1");
  return tx;
}

function verifyRange(name) {
  const {
    Prepared: [Prepared],
    BatchCommitment,
    ReplayCommitment,
    Range,
    RangePublicationCommitment,
  } = json(name + ".inputs.json");
  const {
    acceptedID,
    publicValues,
    transactionHash,
    checkpoint,
    historyCheckpoint,
    registeredHistoryVersion,
  } = json(name + ".accepted.json");
  assert.equal(historyCheckpoint.HistoryVersion, registeredHistoryVersion);
  checkHistoryCheckpoint(
    { id: checkpoint, registration: historyCheckpoint },
    json("route.json"),
    json("source/authority.json"),
  );
  assert.equal(sliceHex(publicValues, 224, 256), checkpoint);
  const {
    Batches: [{ Register }],
    Accept,
  } = Ranges.find(({ Accept }) => Accept.topics[1] === acceptedID);
  const registration = decodeEventLog({ abi, data: Register.data, topics: Register.topics });
  assert.equal(registration.eventName, "BatchRegistered");
  const { manifest } = registration.args;
  assert.equal(size(Register.data), 320);
  assert.equal(manifest, encodeManifest(Prepared.Manifest));
  assert.equal(batchID(manifest), Prepared.ID);
  assert.equal(registration.args.batchID, Prepared.ID);
  const accepted = decodeEventLog({ abi, data: Accept.data, topics: Accept.topics });
  assert.equal(accepted.eventName, "RangeAccepted");
  assert.deepEqual(accepted.args.batches, [Prepared.ID]);
  assert.equal(accepted.args.batchCommitment, BatchCommitment);
  assert.equal(size(publicValues), 896);
  assert.equal(accepted.args.proofConfigHash, sliceHex(publicValues, 64, 96));
  assert.equal(BatchCommitment, sliceHex(publicValues, 128, 160));
  assert.equal(ReplayCommitment, sliceHex(publicValues, 160, 192));
  assert.equal(RangePublicationCommitment, sliceHex(publicValues, 192, 224));
  assert.equal(Accept.transactionHash, transactionHash);
  const carrier = transaction(Register);
  const publication = decodeFunctionData({ abi, data: carrier.input });
  assert.equal(publication.functionName, "publishDA");
  assert.deepEqual(publication.args[0], packedManifest(Prepared.Manifest));
  assert.deepEqual(carrier.blobVersionedHashes, Prepared.BlobVersionedHashes);
  assert.equal(Prepared.BlobVersionedHashes.length, 1);
  assert.equal(size(carrier.input), 356);
  const { input } = transaction(Accept);
  assert.equal(size(input), 676);
  const acceptance = decodeFunctionData({ abi, data: input });
  assert.equal(acceptance.functionName, "acceptRange");
  const [configHash, claim, proof] = acceptance.args;
  assert.equal(configHash, accepted.args.proofConfigHash);
  assert.deepEqual(claim.batches, [Prepared.ID]);
  assert.equal(claim.range, Range);
  assert.equal(claim.replayCommitment, ReplayCommitment);
  assert.equal(claim.historyCheckpointID, checkpoint);
  assert.deepEqual(claim.post, accepted.args.post);
  assert.equal(proof, keccak256(publicValues));
  return {
    manifest,
    historyCheckpoint,
    registeredHistoryVersion,
    Prepared,
    batchCommitment: BatchCommitment,
    replayCommitment: ReplayCommitment,
    range: Range,
    rangePublicationCommitment: RangePublicationCommitment,
    calldata: input,
    publicValues,
    acceptedID,
  };
}

const fulu = verifyRange("fulu");
verifyRange("gloas");
const { Prepared } = fulu;

assert.equal(Prepared.Manifest.startHeight, 1);
assert.equal(Prepared.Manifest.endHeight, 2);

const blob = read("fulu.blobs");
assert.equal(blob.length, 4096 * 32);
const payload = Buffer.alloc(4096 * 31);
for (let i = 0; i < 4096; i++) {
  assert.equal(blob[32 * i], 0);
  blob.copy(payload, 31 * i, 32 * i + 1, 32 * i + 32);
}
const end = Prepared.Manifest.encodedLength;
assert.ok(end > 0 && end <= payload.length);
assert.ok(payload.subarray(end).every((value) => value === 0));
const vector = {
  manifest: fulu.manifest,
  stream: toHex(payload.subarray(0, end)),
  batchID: Prepared.ID,
  blobVersionedHashes: Prepared.BlobVersionedHashes,
  batchCommitment: fulu.batchCommitment,
  replayCommitment: fulu.replayCommitment,
  range: fulu.range,
  rangePublicationCommitment: fulu.rangePublicationCommitment,
  calldata: fulu.calldata,
  historyCheckpoint: fulu.historyCheckpoint,
  registeredHistoryVersion: fulu.registeredHistoryVersion,
  publicValues: fulu.publicValues,
  acceptedID: fulu.acceptedID,
};
writeFileSync(join(work, "accepted-range.json"), stringifyProtocolJSON(vector) + "\n");
