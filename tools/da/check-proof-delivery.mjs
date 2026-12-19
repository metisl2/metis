// Read-only joint gate for a public Signature Proof covering one complete accepted Batch.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { decodeEventLog, decodeFunctionData, hexToBytes, toHex } from "viem";
import { batchCommitment } from "@metisl2/sdk/settlement";
import { parseProtocolJSON } from "./protocol-json.mjs";

export function decodeSignatureJournal(bytes) {
  assert.equal(bytes.length, 152);
  return {
    NetworkInstanceID: toHex(bytes.subarray(0, 32)),
    ProtocolVersion: bytes.readUInt32BE(32),
    SignatureProofVersion: bytes.readUInt32BE(36),
    StartHeight: bytes.readBigUInt64BE(40),
    EndHeight: bytes.readBigUInt64BE(48),
    ParentBlockID: toHex(bytes.subarray(56, 88)),
    LastBlockID: toHex(bytes.subarray(88, 120)),
    AuthListCommitment: toHex(bytes.subarray(120)),
  };
}

if (import.meta.main) {
  const [
    nodeBinary,
    daBinary,
    config,
    journalFile,
    artifact,
    aggregate,
    network,
    datadir,
    route,
    evidence,
    accepted,
  ] = process.argv.slice(2);
  assert.equal(
    process.argv.length,
    13,
    "usage: node tools/da/check-proof-delivery.mjs NODE DA CONFIG JOURNAL ARTIFACT AGGREGATE_PROOF NETWORK DATADIR ROUTE L1_EVIDENCE ACCEPTED_ID",
  );
  const run = (binary, ...args) => execFileSync(binary, args, { encoding: "utf8" }).trim();
  const json = (file) => parseProtocolJSON(readFileSync(file));
  const journal = decodeSignatureJournal(readFileSync(journalFile));
  // The node checks both versions against installed history and the local verifier allowlist.
  const artifactID = run(
    nodeBinary,
    "proof",
    "verify",
    config,
    journalFile,
    artifact,
    "--network",
    network,
    "--datadir",
    datadir,
  );
  // An internal Batch endpoint has no AcceptedRecord. Use the log only
  // as a hint for --through, then require the authenticated endpoint and list.
  const log = json(join(evidence, "publications.json")).Ranges.at(-1).Accept;
  const abi = json("contracts/out/L1Settlement.sol/L1Settlement.json").abi;
  const event = decodeEventLog({ abi, data: log.data, topics: log.topics });
  assert.equal(event.eventName, "RangeAccepted");
  const batch = parseProtocolJSON(
    run(
      daBinary,
      "settlement",
      "publications",
      "verify",
      "--network",
      network,
      "--route",
      route,
      "--l1-evidence",
      evidence,
      "--through",
      String(event.args.end),
      "--accepted-id",
      accepted,
    ),
  );
  // A public signature journal authenticates one Batch. For a multi-Batch
  // acceptance run this check for each supplied artifact in list order.
  const selected = batch.Batches.find(
    (b) => BigInt(b.Manifest.startHeight) === journal.StartHeight,
  );
  assert.ok(selected, "journal does not cover a complete settled Batch");
  const m = selected.Manifest;
  assert.equal(batch.AcceptedID, accepted);
  const ids = batch.Batches.map((b) => b.BatchID);
  assert.equal(BigInt(batch.Accepted.H), event.args.end);
  assert.deepEqual(event.args.batches, ids);
  assert.equal(batchCommitment(ids), batch.Accepted.BatchCommitment);
  assert.equal(journal.NetworkInstanceID, m.networkInstanceId);
  assert.equal(journal.StartHeight, BigInt(m.startHeight));
  assert.equal(journal.EndHeight, BigInt(m.endHeight));
  assert.equal(journal.ParentBlockID, m.parentBlockId);
  assert.equal(journal.LastBlockID, m.lastBlockId);
  assert.equal(journal.AuthListCommitment, m.authListCommitment);

  // Publication verification checks these block transactions and receipt logs against
  // their trie roots, the Ethereum finality anchor and the approved proxy code.
  assert.equal(log.topics[1], accepted);
  assert.equal(log.topics[2], batch.Accepted.BatchCommitment);
  const block = json(join(evidence, BigInt(log.blockNumber) + ".block.json"));
  const tx = block.Transactions[Number(BigInt(log.transactionIndex))];
  assert.equal(tx.hash, log.transactionHash);
  assert.equal(tx.to.toLowerCase(), json(route).address.toLowerCase());
  const call = decodeFunctionData({ abi, data: tx.input });
  assert.equal(call.functionName, "acceptRange");
  assert.equal(call.args[0], batch.Accepted.ProofConfigHash);
  assert.deepEqual(call.args[1].batches, ids);
  const proof = readFileSync(aggregate);
  assert.ok(proof.length > 0);
  assert.ok(
    proof.equals(hexToBytes(call.args[2])),
    "delivered aggregate differs from finalized acceptRange calldata",
  );
  console.log(
    JSON.stringify({
      artifactID,
      protocolVersion: journal.ProtocolVersion,
      signatureProofVersion: journal.SignatureProofVersion,
      batchID: selected.BatchID,
      batchCommitment: batch.Accepted.BatchCommitment,
      acceptedID: accepted,
      transactionHash: tx.hash,
      aggregateProofBytes: proof.length,
    }),
  );
}
