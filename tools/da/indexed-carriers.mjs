import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { createPublicClient, http } from "viem";
import { checkCarriers } from "./check-carriers.mjs";
import { beaconOffsets, groupBounds } from "./blob-coverage.mjs";
import { publishedEvent, settlementABI } from "./publication-events.mjs";
import { encodeManifest } from "./manifest.mjs";

const work = process.argv[2];
const read = (name) => JSON.parse(readFileSync(work + "/" + name));
const { bn1, el1 } = read("sources.json");
const { address, fromBlock } = read("route.json");
const publisher = read("publisher.account.json").Domain.Sender;
const el = createPublicClient({ transport: http(el1) });
const cl = async (path) => {
  const response = await fetch(bn1 + "/eth/" + path);
  assert(response.ok, path);
  const reply = await response.json();
  assert(!reply.execution_optimistic);
  return reply.data;
};
const genesis = await cl("v1/beacon/genesis");
const { slotSeconds } = read("source/authority.json");
const events = await el.getLogs({
  address,
  event: publishedEvent,
  fromBlock: BigInt(fromBlock),
  toBlock: "latest",
  strict: true,
});
let parent = read("1.status.json").task.Progress.Accepted.BlockID;
let nonce = 0n;
let previous = 0n;
for (let h = 1; h <= 5; h++) {
  const batch = read(h + ".batch.json");
  assert.equal(batch.Manifest.parentBlockId, parent);
  parent = batch.Manifest.lastBlockId;
  const total = batch.BlobVersionedHashes.length;
  const logs = events.filter((l) => l.args.batchID === batch.ID);
  const carriers = [];
  for (const log of logs) {
    const groupIndex = Number(log.args.groupIndex);
    const { offset, count } = groupBounds(total, groupIndex);
    assert(log.blockNumber > previous);
    previous = log.blockNumber;
    const block = await el.getBlock({ blockNumber: log.blockNumber, includeTransactions: true });
    assert.equal(block.hash, log.blockHash);
    assert.equal(BigInt(block.transactions[log.transactionIndex].nonce), nonce++);
    const slot = (block.timestamp - BigInt(genesis.genesis_time)) / BigInt(slotSeconds);
    const header = await cl("v1/beacon/headers/" + slot);
    assert(header.canonical);
    const root = header.root;
    const signed = await cl("v2/beacon/blocks/" + root);
    assert.equal(signed.message.body.signed_execution_payload_bid.message.block_hash, block.hash);
    const blobs = await cl("v1/beacon/blobs/" + root);
    const start = beaconOffsets(block.transactions, blobs.length).get(log.transactionHash);
    for (let i = 0; i < count; i++)
      assert.deepEqual(
        Buffer.from(blobs[start + i].slice(2), "hex"),
        readFileSync(work + "/" + h + "." + (offset + i) + ".blob"),
      );
    carriers.push({
      offset,
      count,
      groupIndex,
      txHash: log.transactionHash,
      blockNumber: Number(log.blockNumber),
      blockHash: block.hash,
      root,
      local: true,
    });
  }
  const report = {
    batchID: batch.ID,
    state: "included",
    offset: 0,
    count: total,
    covered: total,
    carriers,
  };
  await checkCarriers(el, address, publisher, batch, report);
  const bitmap = await el.readContract({
    address,
    abi: settlementABI,
    functionName: "publishedBitmap",
    args: [batch.ID],
  });
  assert.equal(bitmap, (1n << BigInt(total)) - 1n);
  assert.equal(
    "0x" + readFileSync(work + "/" + h + ".abi").toString("hex"),
    encodeManifest(batch.Manifest),
  );
  writeFileSync(
    work + "/" + h + ".publication.json",
    JSON.stringify(
      { ...report, bitmap: String(bitmap), archive: read("da-archive.json") },
      null,
      2,
    ),
  );
}
assert.equal(parent, read("head.json").BlockID);
assert.equal(BigInt(await el.getTransactionCount({ address: publisher })), nonce);
