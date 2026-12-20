// Force an EL branch replacement around a real type-3 publication. The
// journaled retry uses the original signed transaction with no Prepared reader.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createPublicClient, http } from "viem";
const [work, batch, url, nextBatch] = process.argv.slice(2);
const { address, execution } = JSON.parse(readFileSync(join(work, "route.json")));
const reader = createPublicClient({ transport: http(execution), cacheTime: 0 });
const abi = JSON.parse(readFileSync("contracts/out/L1Settlement.sol/L1Settlement.json")).abi;
const replicas = process.env.METIS_DA_ARCHIVE_CONFIG;
const publisher = join(work, "publisher.account.json");
const runPublisher = (source, key, archive, id, count, measure = false, offset = 0) => {
  const result = execFileSync(
    join(work, "publish.test"),
    ["-test.run", "^TestPublishDevelopmentEL$"],
    {
      env: {
        ...process.env,
        METIS_DA_ARCHIVE_CONFIG: archive,
        METIS_DA_ANVIL_ROUTE: join(work, "route.json"),
        METIS_DA_ANVIL_BATCH: id,
        METIS_DA_ANVIL_OFFSET: String(offset),
        METIS_DA_ANVIL_COUNT: String(count),
        METIS_DA_ANVIL_MEASURE: measure ? "1" : "",
        METIS_DA_ANVIL_PREPARED: source,
        METIS_DA_ANVIL_CONFIG: key,
        METIS_DA_ANVIL_PERMISSION: join(work, "publication-permit.json"),
      },
      encoding: "utf8",
    },
  )
    .split("\n")
    .map((line) => (line.startsWith("{") ? JSON.parse(line) : {}))
    .find((r) => r.carriers?.length);
  assert.equal(result.batchID, id);
  assert.equal(result.offset, offset);
  assert.equal(result.covered, count);
  const status = JSON.parse(readFileSync(JSON.parse(readFileSync(key)).StatusFile));
  assert.equal(result.accountPending, status.pendingNonces > 0 || Boolean(status.frozen));
  return result;
};
const publish = (source, key = publisher, archive = replicas, id = batch) => {
  const result = runPublisher(source, key, archive, id, id === batch ? 1 : 6);
  assert.equal(result.carriers.length, 1);
  return result.carriers[0].txHash;
};
// Each failed call exits the process. Verify both the durable send count
// and the EL pending nonce before restarting with both archives available.
const archiveGate = async (source, expectedAttempts) => {
  const { Sender: address } = JSON.parse(readFileSync(publisher)).Domain;
  const targets = JSON.parse(readFileSync(replicas));
  assert.equal(targets.length, 2);
  const nonce = () => reader.getTransactionCount({ address, blockTag: "pending" });
  const before = await nonce();
  const config = join(work, "unavailable.json");
  let signed;
  for (const failed of [0, 1]) {
    const bucket = "missing-da-replica-" + failed;
    writeFileSync(
      config,
      JSON.stringify(targets.map((t, i) => (i === failed ? { ...t, Bucket: bucket } : t))),
    );
    assert.throws(
      () => publish(source, publisher, config),
      (err) => err.stdout.includes("archive " + bucket) && err.stdout.includes("Blob 0"),
    );
    assert.equal(await nonce(), before);
    const status = JSON.parse(readFileSync(join(work, "publisher.status.json")));
    assert.equal(status.lastError, "archive");
    const versions = status.pending.Versions;
    assert.deepEqual(
      versions.map((v) => v.Attempts),
      expectedAttempts,
    );
    assert.ok(versions.every((v) => v.SigningAttempts === 1));
    const hashes = versions.map((v) => v.Hash);
    if (signed) assert.deepEqual(hashes, signed);
    signed = hashes;
  }
  return signed.at(-1);
};
// Use identical frozen data and the same Osaka state. Warm the required replicas
// once and isolate the three experimental account journals from reorg recovery.
const measurements = [];
for (const limit of [0, 1, 6]) {
  const saved = await reader.request({ method: "evm_snapshot" });
  const config = join(work, "compare-" + limit + ".json");
  const account = JSON.parse(readFileSync(publisher));
  account.JournalRoot = join(work, "journal-" + limit);
  account.StatusFile = join(work, "status-" + limit + ".json");
  account.MaxBlobsPerTx = limit;
  writeFileSync(config, JSON.stringify(account));
  const result = runPublisher(url, config, replicas, nextBatch, 9, true);
  assert.equal(result.SigningAttempts, limit === 1 ? 9 : 2);
  assert.deepEqual(
    result.carriers.map((c) => c.count),
    limit === 1 ? Array(9).fill(1) : [6, 3],
  );
  let gas = 0,
    blobGas = 0,
    bytes = 0;
  for (const c of result.carriers) {
    const tx = await reader.getTransaction({ hash: c.txHash });
    const receipt = await reader.getTransactionReceipt({ hash: c.txHash });
    assert.equal(receipt.status, "success");
    assert.equal(tx.input.slice(0, 10), c.offset === 0 ? "0xd1951ee2" : "0xcd12ea18");
    assert.equal(receipt.logs.length, c.offset === 0 ? 2 : 1);
    assert.equal(tx.blobVersionedHashes.length, c.count);
    gas += Number(receipt.gasUsed);
    blobGas += Number(receipt.blobGasUsed);
    bytes += (tx.input.length - 2) / 2;
  }
  assert.equal(blobGas, 9 * 131072);
  assert.equal(
    await reader.readContract({ address, abi, functionName: "publishedBitmap", args: [nextBatch] }),
    511n,
  );
  assert.equal(await reader.request({ method: "evm_revert", params: [saved] }), true);
  if (!limit) continue;
  const replay = await reader.request({ method: "evm_snapshot" });
  for (let j = 0; j < result.carriers.length; j++) await reader.request({ method: "evm_mine" });
  // The full registration and all compact calls disappeared together.
  // An isolated retry of a later singleton must point to the local nonce gap.
  if (limit === 1) {
    assert.throws(
      () => runPublisher("http://127.0.0.1:0", config, replicas, nextBatch, 1, false, 8),
      (err) => err.stdout.includes("resolve nonce 0 before compact nonce 8"),
    );
    const pending = JSON.parse(readFileSync(account.StatusFile));
    assert.equal(pending.nextNonce, 0);
    assert.equal(pending.pendingNonces, 9);
    assert.notEqual(pending.lastError, "waiting_for_registration");
  }
  const recovered = runPublisher("http://127.0.0.1:0", config, replicas, nextBatch, 9, true);
  assert.deepEqual(
    recovered.carriers.map((c) => c.txHash),
    result.carriers.map((c) => c.txHash),
  );
  assert.equal(recovered.SigningAttempts, result.SigningAttempts);
  let previous = 0n;
  for (const c of recovered.carriers) {
    const receipt = await reader.getTransactionReceipt({ hash: c.txHash });
    assert.ok(receipt.blockNumber > previous);
    assert.equal(receipt.status, "success");
    assert.equal(receipt.logs.length, c.offset === 0 ? 2 : 1);
    previous = receipt.blockNumber;
  }
  assert.equal(
    await reader.readContract({ address, abi, functionName: "publishedBitmap", args: [nextBatch] }),
    511n,
  );
  assert.equal(await reader.request({ method: "evm_revert", params: [replay] }), true);
  measurements.push({ limit, gas, blobGas, bytes, recoveryMS: recovered.WallMS, ...result });
}
assert.ok(measurements[0].gas > measurements[1].gas);
assert.ok(measurements[0].bytes > measurements[1].bytes);
writeFileSync(join(work, "publisher-comparison.json"), JSON.stringify(measurements, null, 2));
const snapshot = await reader.request({ method: "evm_snapshot" });
const firstSigned = await archiveGate(url, [0]);
const hash = publish(url);
assert.equal(hash, firstSigned);
// A fresh authorized sender observes the same frozen shard without spending a nonce.
const relayKey = join(work, "relay.account.json");
assert.equal(publish(url, relayKey), hash);
assert.equal(publish("http://127.0.0.1:0", relayKey), hash);
const old = await reader.getTransactionReceipt({ hash });
const nextHash = publish(url, publisher, replicas, nextBatch);
const nextReceipt = await reader.getTransactionReceipt({ hash: nextHash });
assert.ok(nextReceipt.blockNumber > old.blockNumber);
assert.equal(nextReceipt.logs.at(-1).topics[1], nextBatch);
const statusOf = () => JSON.parse(readFileSync(join(work, "publisher.status.json")));
const cost = (r) => r.gasUsed * r.effectiveGasPrice + r.blobGasUsed * r.blobGasPrice;
const daily = BigInt(JSON.parse(readFileSync(publisher)).DailyBudgetWei);
assert.equal(BigInt(statusOf().dailyRemainingWei), daily - cost(old) - cost(nextReceipt));
assert.equal(old.logs.at(-1).topics[1], batch);
const registered = () =>
  reader.readContract({ address, abi, functionName: "publishedBitmap", args: [batch] });
assert.equal(await registered(), 1n);
const firstTx = await reader.getTransaction({ hash });
const secondTx = await reader.getTransaction({ hash: nextHash });
assert.equal(secondTx.nonce, firstTx.nonce + 1);
assert.equal(await reader.request({ method: "evm_revert", params: [snapshot] }), true);
assert.equal(await registered(), 0n);
assert.equal(await reader.request({ method: "eth_getTransactionReceipt", params: [hash] }), null);
assert.equal(
  await reader.request({ method: "eth_getTransactionReceipt", params: [nextHash] }),
  null,
);
// Require a competing block at the recorded height before rolling back fees.
async function mineThrough(height) {
  const current = await reader.getBlockNumber({ cacheTime: 0 });
  for (let i = current; i < height; i++) await reader.request({ method: "evm_mine" });
}
await mineThrough(nextReceipt.blockNumber);
// Ask for the higher nonce first. Both obligations must reappear, and
// the caller must resolve the lower one before attempting another send.
const offline = "http://127.0.0.1:0";
assert.throws(
  () => publish(offline, publisher, replicas, nextBatch),
  (err) => err.stdout.includes("a different intent already reserves this nonce"),
);
const rewound = statusOf();
assert.equal(rewound.nextNonce, 0);
assert.equal(rewound.pendingNonces, 2);
assert.equal(rewound.pending.Versions[0].Hash, hash);
assert.equal(BigInt(rewound.dailyRemainingWei) + BigInt(rewound.reservedWei), daily);
const risks = [firstTx, secondTx].map(
  (tx) =>
    tx.gas * tx.maxFeePerGas +
    131072n * BigInt(tx.blobVersionedHashes.length) * tx.maxFeePerBlobGas,
);
assert.equal(BigInt(rewound.reservedWei), risks[0] + risks[1]);
// Reconcile the peer's orphan even though it has no signed sidecar to replay.
assert.throws(
  () => publish("", relayKey),
  (err) => err.stdout.includes("requires a Prepared URL"),
);
const today = (await reader.getBlock()).timestamp / 86400n;
await reader.request({
  method: "evm_setNextBlockTimestamp",
  params: [Number((today + 1n) * 86400n)],
});
await reader.request({ method: "evm_mine" });
const retryBranch = await reader.request({ method: "evm_snapshot" });
await reader.request({ method: "evm_mine" });
assert.equal(await archiveGate("http://127.0.0.1:0", [1]), hash);
assert.equal(publish("http://127.0.0.1:0"), hash);
const replacement = await reader.getTransactionReceipt({ hash });
assert.notEqual(replacement.blockHash, old.blockHash);
assert.equal(await registered(), 1n);
assert.equal(publish(offline, publisher, replicas, nextBatch), nextHash);
const nextReplay = await reader.getTransactionReceipt({ hash: nextHash });
assert.notEqual(nextReplay.blockHash, nextReceipt.blockHash);
assert.equal(
  (await reader.getBlock({ blockHash: nextReplay.blockHash })).timestamp / 86400n,
  today + 1n,
);
assert.equal(statusOf().reservedWei, "0");
assert.equal(BigInt(statusOf().dailyRemainingWei), daily - cost(replacement) - cost(nextReplay));
const originalTx = await reader.getTransaction({ hash });
assert.equal(await reader.request({ method: "evm_revert", params: [retryBranch] }), true);
await mineThrough(nextReplay.blockNumber - 1n);
await reader.request({
  method: "anvil_setNextBlockBaseFeePerGas",
  params: ["0x" + (4n * originalTx.maxFeePerGas).toString(16)],
});
await reader.request({ method: "evm_mine" });
const replacementSigned = await archiveGate("http://127.0.0.1:0", [2, 0]);
const repriced = publish("http://127.0.0.1:0");
assert.equal(repriced, replacementSigned);
assert.notEqual(repriced, hash);
const newTx = await reader.getTransaction({ hash: repriced });
assert.equal(newTx.nonce, originalTx.nonce);
assert.equal(newTx.gas, originalTx.gas);
assert.deepEqual(newTx.blobVersionedHashes, originalTx.blobVersionedHashes);
assert.equal(newTx.input, originalTx.input);
assert.equal((await reader.getTransactionReceipt({ hash: repriced })).logs.at(-1).topics[1], batch);
assert.equal(await registered(), 1n);
const status = ["publisher", "relay"].map(
  (name) => JSON.parse(readFileSync(join(work, name + ".status.json"))).task,
);
const observed = status.find(
  (o) => o.Index === 0 && o.Publisher.toLowerCase() === originalTx.from.toLowerCase(),
);
const relay = status.find(
  (o) => o.Index === 0 && o.Publisher.toLowerCase() !== originalTx.from.toLowerCase(),
);
assert.equal(relay.Included, null);
assert.equal(relay.PastInclusions.length, 1);
assert.equal(relay.PastInclusions[0].TxHash, hash);
assert.equal(relay.PastInclusions[0].BlockHash, old.blockHash);
assert.ok(Date.parse(relay.PastInclusions[0].NoLongerObservedAt) > 0);
assert.equal(relay.FirstBroadcastAttempt, null);
assert.equal(relay.FirstBroadcastObserved, null);
assert.equal(relay.SignedVersions, undefined);
assert.ok(observed);
assert.ok(Date.parse(observed.PreparedAt) > 0);
assert.equal(observed.FirstBroadcastAttempt.TxHash, hash);
assert.equal(observed.FirstBroadcastObserved.TxHash, hash);
assert.equal(observed.Included.TxHash, repriced);
assert.deepEqual(
  observed.PastInclusions.map((p) => p.BlockHash),
  [old.blockHash, replacement.blockHash],
);
assert.ok(
  observed.PastInclusions.every(
    (p) => Date.parse(p.NoLongerObservedAt) >= Date.parse(p.ObservedAt),
  ),
);
assert.equal(
  observed.Included.BlockHash,
  (await reader.getTransactionReceipt({ hash: repriced })).blockHash,
);
const nextRepriced = publish(offline, publisher, replicas, nextBatch);
const last = await reader.getTransactionReceipt({ hash: nextRepriced });
assert.equal(last.logs.at(-1).topics[1], nextBatch);
assert.equal(statusOf().nextNonce, 2);
assert.equal(statusOf().reservedWei, "0");
assert.equal(
  BigInt(statusOf().dailyRemainingWei),
  daily - cost(last) - cost(await reader.getTransactionReceipt({ hash: repriced })),
);
console.log(
  JSON.stringify({
    nextHash,
    nextRepriced,
    restoredWei: rewound.reservedWei,
    transaction: hash,
    repriced,
    original: old.blockHash,
    replacement: replacement.blockHash,
    batch,
  }),
);
