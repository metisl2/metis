// Package signed history, unsigned carriers and receipts from finalized publication evidence.
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { create } from "tar";
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";

const [work, mode] = process.argv.slice(2);
const json = (file) => parseProtocolJSON(readFileSync(join(work, file)));
assert.ok(mode === "capacity" || mode === "maximum-recovery");
const capacity = mode === "capacity";
const last = capacity ? "tail" : "maximum";
const report = capacity ? "da-recovered.json" : "recovered.json";
const finalized = json(report);
const tail = json(last + ".accepted.json");
assert.equal(finalized.Gap ?? null, null);
assert.equal(finalized.TargetAcceptedID, tail.acceptedID);
assert.equal(finalized.VerifiedThrough, tail.height);
const files = [report];
const names = [];
if (capacity) {
  assert.equal(json("gloas.batch.json").BlobVersionedHashes.length, 133);
  names.push("gloas");
  for (let h = 1; h <= tail.height; h++) {
    for (const suffix of ["ssz", "witness.rlp", "header.rlp"]) files.push(`history/${h}.${suffix}`);
  }
} else {
  files.push("maximum.json");
  const finalStart = json("maximum.batch.json").Manifest.startHeight;
  for (let h = 0; h + 1 < finalStart;) {
    const name = "parent-" + h;
    const m = json(name + ".batch.json").Manifest;
    assert.equal(m.startHeight, h + 1);
    assert.ok(m.endHeight >= m.startHeight && m.endHeight < finalStart);
    names.push(name);
    h = m.endHeight;
  }
}
names.push(last);
const evidence = "publication-evidence-" + last;
const ranges = json(join(evidence, "publications.json")).Ranges;
assert.equal(names.length, ranges.length);
for (const name of names) {
  files.push(name + (capacity ? ".inputs.json" : ".batch.json"), name + ".blobs");
  const accepted = json(name + ".accepted.json");
  const range = ranges.find(({ Accept }) => Accept.topics[1] === accepted.acceptedID);
  assert.ok(range);
  const log = range.Accept;
  const block = json(join(evidence, BigInt(log.blockNumber) + ".block.json"));
  const acceptIndex = Number(BigInt(log.transactionIndex));
  const acceptance = block.Transactions[acceptIndex];
  const receipt = block.Receipts[acceptIndex];
  assert.equal(acceptance.hash, log.transactionHash);
  assert.equal(receipt.transactionHash, accepted.transactionHash);
  assert.equal(receipt.blockHash, accepted.blockHash);
  assert.equal(receipt.status, "0x1");
  writeFileSync(join(work, name + ".receipt.json"), JSON.stringify(receipt) + "\n");
  const publications = new Map();
  for (const entry of range.Members.flatMap((member) => [member.Register, ...member.Blobs])) {
    if (publications.has(entry.transactionHash)) continue;
    const published = json(join(evidence, BigInt(entry.blockNumber) + ".block.json"));
    const index = Number(BigInt(entry.transactionIndex));
    const transaction = published.Transactions[index],
      paid = published.Receipts[index];
    assert.equal(transaction.hash, entry.transactionHash);
    assert.equal(paid.transactionHash, entry.transactionHash);
    assert.equal(paid.status, "0x1");
    publications.set(transaction.hash, {
      hash: transaction.hash,
      calldataBytes: (transaction.input.length - 2) / 2,
      gas: BigInt(paid.gasUsed),
      blobGas: BigInt(paid.blobGasUsed ?? 0),
      feeWei:
        BigInt(paid.gasUsed) * BigInt(paid.effectiveGasPrice) +
        BigInt(paid.blobGasUsed ?? 0) * BigInt(paid.blobGasPrice ?? 0),
    });
  }
  const prices = Array.from(publications.values());
  const acceptanceFeeWei = BigInt(receipt.gasUsed) * BigInt(receipt.effectiveGasPrice);
  const cost = {
    acceptedID: accepted.acceptedID,
    acceptanceGas: BigInt(receipt.gasUsed),
    acceptanceCalldataBytes: (acceptance.input.length - 2) / 2,
    acceptanceFeeWei,
    publications: prices,
    publicationGas: prices.reduce((sum, p) => sum + p.gas, 0n),
    blobGas: prices.reduce((sum, p) => sum + p.blobGas, 0n),
    publicationCalldataBytes: prices.reduce((sum, p) => sum + p.calldataBytes, 0),
    publicationAndAcceptanceFeeWei: prices.reduce((sum, p) => sum + p.feeWei, acceptanceFeeWei),
  };
  writeFileSync(join(work, name + ".cost.json"), stringifyProtocolJSON(cost) + "\n");
  files.push(name + ".accepted.json", name + ".receipt.json", name + ".cost.json");
}
for (const file of ["manifest", "authority", "commitments", "evidence"])
  files.push("source/" + file + ".json");
await create(
  {
    cwd: work,
    file: join(work, mode + "-history.tar.gz"),
    strict: true,
    portable: true,
    noMtime: true,
    gzip: true,
  },
  files.sort(),
);
