// Force an EL branch replacement around a real type-3 publication. The
// journaled retry uses the original signed transaction with no Prepared reader.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { createPublicClient, http } from "viem";
const [work, batch, url] = process.argv.slice(2);
const { address, execution } = JSON.parse(readFileSync(join(work, "route.json")));
const reader = createPublicClient({ transport: http(execution), cacheTime: 0 });
const abi = JSON.parse(readFileSync("contracts/out/L1Settlement.sol/L1Settlement.json")).abi;
const publish = (source, key = join(work, "publisher.key")) =>
  execFileSync(join(work, "publish.test"), ["-test.run", "^TestPublishDevelopmentEL$"], {
    env: {
      ...process.env,
      METIS_DA_ANVIL_ROUTE: join(work, "route.json"),
      METIS_DA_ANVIL_BATCH: batch,
      METIS_DA_ANVIL_PREPARED: source,
      METIS_DA_ANVIL_KEY: key,
      METIS_DA_ANVIL_JOURNAL: join(work, "journal"),
    },
    encoding: "utf8",
  })
    .split("\n")
    .find((line) => /^0x[0-9a-f]{64}$/.test(line));
const snapshot = await reader.request({ method: "evm_snapshot" });
const hash = publish(url);
// A fresh authorized sender observes the same frozen shard without spending a nonce.
const relayKey = join(work, "relay.key");
assert.equal(publish(url, relayKey), hash);
assert.equal(publish("http://127.0.0.1:0", relayKey), hash);
const old = await reader.getTransactionReceipt({ hash });
const publication = old.logs.at(-1).topics[2];
const registered = () =>
  reader.readContract({ address, abi, functionName: "publications", args: [publication] });
assert.equal(await registered(), true);
assert.equal(await reader.request({ method: "evm_revert", params: [snapshot] }), true);
assert.equal(await registered(), false);
assert.equal(await reader.request({ method: "eth_getTransactionReceipt", params: [hash] }), null);
// Reconcile the peer's orphan even though it has no signed sidecar to replay.
assert.throws(
  () => publish("", relayKey),
  (err) => err.stdout.includes("requires a Prepared URL"),
);
const retryBranch = await reader.request({ method: "evm_snapshot" });
await reader.request({ method: "evm_mine" });
assert.equal(publish("http://127.0.0.1:0"), hash);
const replacement = await reader.getTransactionReceipt({ hash });
assert.notEqual(replacement.blockHash, old.blockHash);
assert.equal(await registered(), true);
const originalTx = await reader.getTransaction({ hash });
assert.equal(await reader.request({ method: "evm_revert", params: [retryBranch] }), true);
await reader.request({
  method: "anvil_setNextBlockBaseFeePerGas",
  params: ["0x" + (4n * originalTx.maxFeePerGas).toString(16)],
});
await reader.request({ method: "evm_mine" });
const repriced = publish("http://127.0.0.1:0");
assert.notEqual(repriced, hash);
const newTx = await reader.getTransaction({ hash: repriced });
assert.equal(newTx.nonce, originalTx.nonce);
assert.deepEqual(newTx.blobVersionedHashes, originalTx.blobVersionedHashes);
assert.equal(newTx.input, originalTx.input);
assert.equal(
  (await reader.getTransactionReceipt({ hash: repriced })).logs.at(-1).topics[2],
  publication,
);
assert.equal(await registered(), true);
const firstBlock = await reader.getBlock({ blockNumber: 0n });
const status = execFileSync(
  process.env.METIS_SUBMITTER_BIN ?? "build/metis-submitter",
  [
    "publication-status",
    batch,
    "--network",
    firstBlock.hash,
    "--contract",
    address,
    "--journal",
    join(work, "journal"),
  ],
  { encoding: "utf8" },
)
  .trim()
  .split("\n")
  .map((line) => JSON.parse(line));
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
console.log(
  JSON.stringify({
    transaction: hash,
    repriced,
    original: old.blockHash,
    replacement: replacement.blockHash,
    publication,
  }),
);
