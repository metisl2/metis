import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { createPublicClient, http, isAddressEqual, parseAbi, parseEventLogs } from "viem";

const abi = parseAbi(["event DAPublished(bytes32 indexed batchId, uint32 offset, uint32 count)"]);

// The fixtures use two dedicated senders. Only the relay publishes position 1
// when a relay hash is supplied. Check the complete event even for subranges.
export async function checkCarriers(
  el,
  registry,
  publisher,
  batch,
  report,
  relay,
  start = 0,
  count = batch.BlobVersionedHashes.length,
) {
  assert.equal(report.batchID, batch.ID);
  assert.equal(report.state, "included");
  assert.equal(report.offset, start);
  assert.equal(report.count, count);
  assert.equal(report.covered, count);
  let next = start;
  let sawRelay = false;
  for (const c of report.carriers) {
    const p = c.publication;
    assert.equal(c.offset, next);
    assert.ok(Number.isSafeInteger(c.count) && c.count > 0);
    next += c.count;
    assert.ok(p.offset <= c.offset && next <= p.offset + p.count);
    assert.ok(p.offset + p.count <= batch.BlobVersionedHashes.length);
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
    assert.equal(block.transactions[receipt.transactionIndex], hash);
    const logs = parseEventLogs({ abi, logs: receipt.logs });
    assert.ok(
      logs.some(
        ({ address, args }) =>
          isAddressEqual(address, registry) &&
          args.batchId === batch.ID &&
          args.offset === p.offset &&
          args.count === p.count,
      ),
    );
    assert.deepEqual(
      tx.blobVersionedHashes,
      batch.BlobVersionedHashes.slice(p.offset, p.offset + p.count),
    );
    assert.equal(c.local, isAddressEqual(tx.from, publisher));
    if (!c.local) {
      assert.equal(hash, relay);
      assert.equal(c.offset, 1);
      assert.equal(c.count, 1);
      sawRelay = true;
    }
  }
  assert.equal(next, start + count);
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
