// Export the Gloas H1–H2 fixture only after finalized replay has authenticated the two ranges.
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { decodeEventLog, decodeFunctionData, keccak256, size, sliceHex, toHex } from "viem";
import { checkHistoryCheckpoint } from "../genesis/checkpoint.mjs";
import { unpackBlob } from "./blob-packing.mjs";
import { batchID, encodeManifest, packedManifest } from "./manifest.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import { readVerifiedInputs } from "./verified-inputs.mjs";

import { checkedEvent, evidenceTransaction, compareLogs } from "./publication-events.mjs";
const work = process.argv[2];
const read = (file) => readFileSync(join(work, file));
const json = (file) => parseProtocolJSON(read(file));
const abi = JSON.parse(readFileSync("contracts/out/L1Settlement.sol/L1Settlement.json")).abi;
const evidence = "publication-evidence-next/";
const { Ranges } = json(evidence + "publications.json");
const route = json("route.json");
const recovered = json("recovered.json");
assert.equal(recovered.Gap ?? null, null);
assert.deepEqual(recovered.CommonHead, json("head.json"));
assert.equal(recovered.VerifiedThrough, 5);
assert.equal(recovered.TargetAcceptedID, json("next.accepted.json").acceptedID);
assert.equal(Ranges.length, 2);

function transaction(log) {
  const block = json(evidence + BigInt(log.blockNumber) + ".block.json");
  return evidenceTransaction(log, block).tx;
}

function verifyRange(name) {
  const { inputs } = readVerifiedInputs(work, name, route.network);
  assert.equal(inputs.Prepared.length, 1);
  const {
    Prepared: [Prepared],
    BatchCommitment,
    ReplayCommitment,
    Range,
    RangePublicationCommitment,
  } = inputs;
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
    route,
    json("source/authority.json"),
  );
  assert.equal(sliceHex(publicValues, 224, 256), checkpoint);
  const {
    Batches: [{ Register, Blobs }],
    Accept,
  } = Ranges.find(({ Accept }) => Accept.topics[1] === acceptedID);
  const registration = checkedEvent(Register, route.address, Prepared.ID, "BatchRegistered");
  const manifest = Register.data;
  assert.equal(manifest, encodeManifest(Prepared.Manifest));
  assert.equal(batchID(manifest), Prepared.ID);
  assert.deepEqual(registration.manifest, packedManifest(Prepared.Manifest));
  assert.equal(Blobs.length, 1);
  const [log] = Blobs;
  assert.equal(log.transactionHash, Register.transactionHash);
  assert(compareLogs(Register, log) < 0 && compareLogs(log, Accept) < 0);
  assert.equal(checkedEvent(log, route.address, Prepared.ID, "DAPublished", 1).groupIndex, 0);
  transaction(log);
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
  assert.equal(publication.args[1], 0);
  assert.deepEqual(publication.args[2], []);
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

const first = verifyRange("first");
verifyRange("next");
const { Prepared } = first;

assert.equal(Prepared.Manifest.startHeight, 1);
assert.equal(Prepared.Manifest.endHeight, 2);

const stream = unpackBlob(read("first.blobs"), Prepared.Manifest.encodedLength);
const vector = {
  manifest: first.manifest,
  stream: toHex(stream),
  batchID: Prepared.ID,
  blobVersionedHashes: Prepared.BlobVersionedHashes,
  batchCommitment: first.batchCommitment,
  replayCommitment: first.replayCommitment,
  range: first.range,
  rangePublicationCommitment: first.rangePublicationCommitment,
  calldata: first.calldata,
  historyCheckpoint: first.historyCheckpoint,
  registeredHistoryVersion: first.registeredHistoryVersion,
  publicValues: first.publicValues,
  acceptedID: first.acceptedID,
};
writeFileSync(join(work, "accepted-range.json"), stringifyProtocolJSON(vector) + "\n");
