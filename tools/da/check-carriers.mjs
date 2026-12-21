import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { createPublicClient, http, isAddressEqual, parseEventLogs } from "viem";
import { groupBounds, groupCount, blobHashRoot, publicationCarrier } from "./blob-coverage.mjs";
import { blobCount } from "./blob-packing.mjs";
import { batchID, encodeManifest } from "./manifest.mjs";
import { publishedEvent } from "./publication-events.mjs";

export async function checkCarriers(el, registry, publisher, batch, report, relay, target) {
  const total = blobCount(batch.Manifest.encodedLength);
  assert.equal(batchID(encodeManifest(batch.Manifest)), batch.ID);
  assert.equal(batch.BlobVersionedHashes.length, total);
  assert.equal(blobHashRoot(batch.BlobVersionedHashes), batch.Manifest.blobHashesRoot);
  const groups =
    target === undefined ? Array.from({ length: groupCount(total) }, (_, i) => i) : [target];
  const range = target === undefined ? { offset: 0, count: total } : groupBounds(total, target);
  assert.equal(report.batchID, batch.ID);
  assert.equal(report.groupIndex, target);
  assert.equal(report.state, "included");
  assert.equal(report.offset, range.offset);
  assert.equal(report.count, range.count);
  assert.equal(report.covered, range.count);
  assert.deepEqual(
    report.carriers.map((c) => c.groupIndex),
    groups,
  );
  let sawRelay = false;
  for (const c of report.carriers) {
    const { offset, count } = groupBounds(total, c.groupIndex);
    assert.equal(c.offset, offset);
    assert.equal(c.count, count);
    const hash = c.txHash;
    const [tx, receipt, block] = await Promise.all([
      el.getTransaction({ hash }),
      el.getTransactionReceipt({ hash }),
      el.getBlock({ blockNumber: BigInt(c.blockNumber) }),
    ]);
    assert.equal(receipt.status, "success");
    assert.equal(receipt.transactionHash, hash);
    assert.equal(tx.hash, hash);
    assert.equal(receipt.blockNumber, BigInt(c.blockNumber));
    assert.equal(receipt.blockHash, block.hash);
    assert.equal(tx.blockHash, block.hash);
    assert.equal(tx.transactionIndex, receipt.transactionIndex);
    assert.equal(block.transactions[receipt.transactionIndex], hash);
    const log = parseEventLogs({ abi: [publishedEvent], logs: receipt.logs }).find(
      (l) =>
        isAddressEqual(l.address, registry) &&
        l.args.batchID === batch.ID &&
        l.args.groupIndex === c.groupIndex,
    );
    assert(log);
    assert.deepEqual(
      publicationCarrier(log, tx, total).versionedHashes,
      batch.BlobVersionedHashes.slice(offset, offset + count),
    );
    assert.equal(c.local, isAddressEqual(tx.from, publisher));
    if (!c.local) {
      assert.equal(hash, relay);
      assert.equal(c.groupIndex, 1);
      sawRelay = true;
    }
  }
  assert.equal(sawRelay, Boolean(relay));
}

if (import.meta.main) {
  const [work, route, rpc, prepared, report] = process.argv.slice(2);
  const read = (file) => JSON.parse(readFileSync(file, "utf8"));
  await checkCarriers(
    createPublicClient({ transport: http(rpc) }),
    read(route).address,
    read(work + "/publisher.account.json").Domain.Sender,
    read(prepared),
    read(report),
  );
}
