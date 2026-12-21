import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { decodeEventLog, isAddressEqual } from "viem";
import { publicationGroup } from "./blob-coverage.mjs";
import { batchID, decodeManifest } from "./manifest.mjs";

export const settlementABI = JSON.parse(
  readFileSync(new URL("../../contracts/out/L1Settlement.sol/L1Settlement.json", import.meta.url)),
).abi;
export const publishedEvent = settlementABI.find(
  (x) => x.type === "event" && x.name === "DAPublished",
);

export function checkedEvent(log, address, id, name, total) {
  assert(isAddressEqual(log.address, address));
  assert(!log.removed);
  assert.equal(log.topics.length, 2);
  const event = decodeEventLog({ abi: settlementABI, topics: log.topics, data: log.data });
  assert.equal(event.eventName, name);
  assert.equal(event.args.batchID, id);
  if (name === "BatchRegistered") {
    const decoded = decodeManifest(log.data);
    assert.equal(batchID(log.data), id);
    return { ...event.args, decoded };
  }
  publicationGroup({ ...log, args: event.args }, total);
  return event.args;
}

// The Go evidence uses hex quantities and block-global log indices.
export function compareLogs(a, b) {
  for (const key of ["blockNumber", "transactionIndex", "logIndex"]) {
    const d = BigInt(a[key]) - BigInt(b[key]);
    if (d) return d < 0n ? -1 : 1;
  }
  return 0;
}
export function evidenceTransaction(log, block) {
  const i = Number(BigInt(log.transactionIndex));
  const tx = block.Transactions[i];
  const receipt = block.Receipts[i];
  assert.equal(tx.hash, log.transactionHash);
  assert.equal(receipt.status, "0x1");
  for (const k of ["transactionHash", "blockHash", "blockNumber", "transactionIndex"])
    assert.equal(receipt[k], log[k]);
  const before = block.Receipts.slice(0, i).reduce((sum, r) => sum + r.logs.length, 0);
  const original = receipt.logs[Number(BigInt(log.logIndex)) - before];
  assert.deepEqual(original, log);
  return { tx, receipt };
}
