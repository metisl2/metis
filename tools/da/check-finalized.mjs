// Read the observer's actual RPC and compare with contract state at its
// authenticated EL target. The observer itself never sees these expectations.
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { createPublicClient, http, parseAbi, parseAbiItem } from "viem";

import { checkCarriers } from "./check-carriers.mjs";
import { batchID, encodeManifest } from "./manifest.mjs";
import { witnessHead } from "./native.mjs";

const [work, step] = process.argv.slice(2);
const stage = Number(step);
const read = (name) => JSON.parse(readFileSync(join(work, name)));

const route = read("route.json");
const el = createPublicClient({ transport: http(route.execution) });
const contract = {
  address: route.address,
  abi: parseAbi([
    "function latestAcceptedHeight() view returns (uint64)",
    "function publishedBitmap(bytes32) view returns (uint256)",
  ]),
};
const h2 = witnessHead(work, 2);
if (step === "prefix") {
  const batches = [read("fulu.batch.json"), read("gloas.batch.json")];
  const evidence = { network: route.network, instance: route.instance, fromBlock: route.fromBlock };
  const accepted = await el.getTransactionReceipt({
    hash: read("fulu.accepted.json").transactionHash,
  });
  evidence.acceptedBlock = Number(accepted.blockNumber);
  evidence.publicationBlocks = read("gloas.publication.json").carriers.map((c) => c.blockNumber);
  assert.ok(evidence.publicationBlocks.length > 0);
  assert.ok(evidence.publicationBlocks.every((n) => n < evidence.acceptedBlock));
  for (const phase of ["authenticate", "restart"]) {
    const observation = read("da-prefix-" + phase + ".json");
    const { Result: result, Sync: sync } = observation;
    assert.deepEqual(result.Finalized, h2);
    assert.deepEqual(result.daFinalized, read("head.json"));
    assert.deepEqual(result.daFinalized, result.Local);
    assert.equal(sync.Scan, sync.Target);
    const blockNumber = BigInt(sync.Scan);
    const block = await el.getBlock({ blockNumber });
    assert.equal(block.hash, sync.TargetHash);
    observation.batches = await Promise.all(
      batches.map(async ({ ID, Manifest, BlobVersionedHashes }) => {
        const expected = (1n << BigInt(BlobVersionedHashes.length)) - 1n;
        const actual = await el.readContract({
          ...contract,
          blockNumber,
          functionName: "publishedBitmap",
          args: [ID],
        });
        assert.equal(actual, expected);
        return { ID, Manifest, expected: expected.toString(16), actual: actual.toString(16) };
      }),
    );
    evidence[phase] = observation;
  }
  assert.equal(await el.readContract({ ...contract, functionName: "latestAcceptedHeight" }), 2n);
  writeFileSync(join(work, "da-prefix.json"), JSON.stringify(evidence, null, 2));
  process.exit(0);
}
const { rpc, status } = read("observer/ready.json");
const batches = [
  read("first.json"),
  ...readFileSync(join(work, "tail.jsonl"), "utf8").trim().split("\n").map(JSON.parse),
];
assert.deepEqual(
  batches.map((b) => [b.Manifest.startHeight, b.Manifest.endHeight]),
  [
    [1, 2],
    [3, 3],
    [4, 5],
  ],
);
for (const { ID, Manifest } of batches) assert.equal(ID, batchID(encodeManifest(Manifest)));
const publisher = read("publisher.account.json").Domain.Sender;
const relayHash = (name) => readFileSync(join(work, name), "utf8").trim();
async function checkReport(scan) {
  const batch = batches[stage === 4 ? 2 : 1];
  const partial = stage === 3;
  const report = read(partial ? "partial.json" : batch.ID + ".publication.json");
  const relay =
    !partial && batch.BlobVersionedHashes.length > 1
      ? relayHash(stage === 4 ? "tail-relay.tx" : "partial.tx")
      : undefined;
  assert.ok(report.carriers.every((c) => c.blockNumber <= scan));
  await checkCarriers(
    el,
    route.address,
    publisher,
    batch,
    report,
    relay,
    partial ? 2 : 0,
    partial ? 7 : batch.BlobVersionedHashes.length,
  );
  if (partial) {
    assert.deepEqual(
      report.carriers.map((c) => c.count),
      [6, 1],
    );
    const last = await el.getTransaction({ hash: report.carriers.at(-1).txHash });
    assert.equal(last.input.slice(0, 10), "0xcd12ea18");
    assert.equal(BigInt("0x" + last.input.slice(74, 138)), (9n << 32n) | 8n);
  }
  return report.carriers;
}
const full = batches.map((b) => (1n << BigInt(b.BlobVersionedHashes.length)) - 1n);
const expected = [
  stage >= 2 ? full[0] : 0n,
  stage >= 5 ? 511n : stage >= 3 ? 510n : 0n,
  stage >= 4 ? full[2] : 0n,
];
const local = read("head.json");
assert.deepEqual([local.H, local.E], [5, 2]);
assert.deepEqual([h2.H, h2.E], [2, 1]);
const want = stage === 1 ? null : stage >= 5 ? local : h2;
const deadline = Date.now() + 420000;
let observation;
for (;;) {
  const sync = await (await fetch(status)).json();
  const reply = await (
    await fetch(rpc, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        jsonrpc: "2.0",
        method: "metis_getSettlementHeads",
        id: 1,
        params: [],
      }),
    })
  ).json();
  const { result } = reply;
  assert.ok(result, JSON.stringify(reply.error));
  assert.deepEqual(result.Local, local);
  for (const key of ["Accepted", "Safe", "Finalized"]) assert.equal(result[key], null);
  assert.deepEqual(result.executionTags, { safe: null, finalized: null });
  assert.ok(Object.hasOwn(result, "daFinalized"));
  assert.equal(await el.readContract({ ...contract, functionName: "latestAcceptedHeight" }), 0n);
  if (stage === 6) assert.deepEqual(result.daFinalized, local);
  const blockNumber = BigInt(sync.Scan);
  if (blockNumber >= BigInt(route.fromBlock) && (stage === 6 || sync.Scan === sync.Target)) {
    const block = await el.getBlock({ blockNumber });
    if (stage !== 6) assert.equal(block.hash, sync.TargetHash);
    const masks = await Promise.all(
      batches.map(({ ID }) =>
        el.readContract({ ...contract, blockNumber, functionName: "publishedBitmap", args: [ID] }),
      ),
    );
    observation = {
      stage,
      sync,
      result,
      hash: block.hash,
      network: route.network,
      instance: route.instance,
      batches: batches.map(({ ID, Manifest }, i) => ({
        ID,
        Manifest,
        expected: Number(expected[i]),
        actual: Number(masks[i]),
      })),
    };
    if (
      masks.every((m, i) => m === expected[i]) &&
      sync.Pending === [0, 0, 0, 1, 2, 0, 0][stage] &&
      sync.Matched === (stage === 4 ? 1 : 0) &&
      result.daFinalized?.H === want?.H
    ) {
      assert.deepEqual(result.daFinalized, want);
      if (stage >= 3 && stage <= 5) observation.carriers = await checkReport(sync.Scan);
      if (stage >= 4) {
        const logs = await el.getLogs({
          address: route.address,
          event: parseAbiItem(
            "event DAPublished(bytes32 indexed batchId, uint32 offset, uint32 count)",
          ),
          args: { batchId: batches[2].ID },
          fromBlock: BigInt(route.fromBlock),
          toBlock: blockNumber,
        });
        observation.tailTransactions = logs.map((log) => log.transactionHash);
        assert.ok(logs.length > 0);
        if (stage === 4) {
          assert.deepEqual(
            new Set(observation.tailTransactions),
            new Set(observation.carriers.map((c) => c.txHash)),
          );
        } else {
          assert.deepEqual(observation.tailTransactions, read("da-stage-4.json").tailTransactions);
        }
      }
      writeFileSync(
        join(work, "da-stage-" + stage + ".json"),
        JSON.stringify(observation, null, 2),
      );
      console.log("DA stage", stage, "scan", sync.Scan, "masks", masks, "H", want?.H ?? null);
      break;
    }
  }
  assert.ok(stage !== 6 && Date.now() < deadline, JSON.stringify(observation ?? { sync, result }));
  await delay(1000);
}
