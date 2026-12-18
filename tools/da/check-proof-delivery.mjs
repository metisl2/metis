// Read-only joint gate for a public Signature Proof covering one complete accepted Batch.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { decodeFunctionData, hexToBytes, toHex } from "viem";
import { parseProtocolJSON } from "./protocol-json.mjs";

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
const journal = readFileSync(journalFile);
assert.equal(journal.length, 208);
const through = journal.readBigUInt64BE(104);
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
    String(through),
    "--accepted-id",
    accepted,
  ),
);
const m = batch.Manifest;
assert.equal(batch.ID, accepted);
assert.equal(toHex(journal.subarray(0, 32)), m.networkInstanceId);
assert.equal(journal.readBigUInt64BE(96), BigInt(m.startHeight));
assert.equal(through, BigInt(m.endHeight));
assert.equal(toHex(journal.subarray(112, 144)), m.parentBlockId);
assert.equal(toHex(journal.subarray(144, 176)), m.lastBlockId);
assert.equal(toHex(journal.subarray(176)), m.authListCommitment);

// Publication verification checks these block transactions and receipt logs against
// their trie roots, the Ethereum finality anchor and the approved proxy code.
const log = json(join(evidence, "publications.json")).Ranges.at(-1).Accept;
assert.equal(log.topics[1], accepted);
assert.equal(log.topics[2], batch.Accepted.BatchID);
const block = json(join(evidence, BigInt(log.blockNumber) + ".block.json"));
const tx = block.Transactions[Number(BigInt(log.transactionIndex))];
assert.equal(tx.hash, log.transactionHash);
assert.equal(tx.to.toLowerCase(), json(route).address.toLowerCase());
const abi = json("contracts/out/L1Settlement.sol/L1Settlement.json").abi;
const call = decodeFunctionData({ abi, data: tx.input });
assert.equal(call.functionName, "acceptRange");
const proof = readFileSync(aggregate);
assert.ok(proof.length > 0);
assert.ok(
  proof.equals(hexToBytes(call.args.at(-1))),
  "delivered aggregate differs from finalized acceptRange calldata",
);
console.log(
  JSON.stringify({
    artifactID,
    batchID: batch.Accepted.BatchID,
    acceptedID: accepted,
    transactionHash: tx.hash,
    aggregateProofBytes: proof.length,
  }),
);
