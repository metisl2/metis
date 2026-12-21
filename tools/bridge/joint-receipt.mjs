// Independently reconcile the dedicated local publisher against the live EL.
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  http,
  parseEther,
  sliceHex,
} from "viem";
import { parseProtocolJSON, stringifyProtocolJSON } from "../da/protocol-json.mjs";
import { checkedEvent } from "../da/publication-events.mjs";
import { blobGroupProof, groupBounds } from "../da/blob-coverage.mjs";
import { batchID } from "../da/manifest.mjs";
import { businessOwner } from "./accounts.mjs";

const [dir, action] = process.argv.slice(2);
const read = (name) => parseProtocolJSON(readFileSync(join(dir, name + ".json")));
const { RPC, Domain, MinBalanceWei, Route } = read("account");
const chain = defineChain({
  id: 754157,
  name: "Local joint spending",
  nativeCurrency: { name: "ETH", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [RPC] } },
});
const transport = http(RPC);
const client = createPublicClient({ chain, transport, cacheTime: 0 });
const address = Domain.Sender;
const before = read("before-crash");
const value = parseEther("0.1");
if (action === "fund") {
  const balance = await client.getBalance({ address });
  assert.equal(balance, BigInt(before.balanceWei));
  assert.ok(balance < BigInt(MinBalanceWei));
  assert.equal(
    await client.getTransactionCount({ address, blockTag: "pending" }),
    Number(before.nextNonce),
  );
  const wallet = createWalletClient({ account: businessOwner, chain, transport });
  const hash = await wallet.sendTransaction({ to: address, value });
  assert.equal((await client.waitForTransactionReceipt({ hash })).status, "success");
} else {
  const { Versions, Included, Intent } = read("report");
  assert.equal(Versions.length, 1);
  const [version] = Versions;
  assert.equal(Number(version.SigningAttempts), 1);
  assert.equal(Number(version.Attempts), 1);
  assert.equal(Intent.Publication.BatchID, read("batch").ID);
  const route = parseProtocolJSON(readFileSync(Route));
  assert.equal(Number(Intent.ProtocolVersion), 0);
  const { pending } = read("executor-pending");
  assert.equal(Number(pending.Intent.ProtocolVersion), 1);
  assert.equal(pending.Versions[0].Reservation.DA.ProtocolVersion, pending.Intent.ProtocolVersion);
  assert.equal(Included.Hash, version.Hash);
  const hash = Included.Hash;
  const receipt = await client.getTransactionReceipt({ hash });
  const tx = await client.getTransaction({ hash });
  assert.equal(tx.type, "eip4844");
  assert.equal(tx.to.toLowerCase(), route.address.toLowerCase());
  assert.equal(batchID(sliceHex(tx.input, 4, 4 + 8 * 32)), Intent.Publication.BatchID);
  const ordered = read("batch").BlobVersionedHashes;
  const { count } = groupBounds(ordered.length, 0);
  assert.equal(tx.input.slice(0, 10), "0xd1951ee2");
  assert.equal(BigInt(sliceHex(tx.input, 260, 292)), 0n);
  assert.equal(BigInt(sliceHex(tx.input, 324, 356)), BigInt(blobGroupProof(ordered, 0).length));
  assert.deepEqual(tx.blobVersionedHashes, ordered.slice(0, count));
  assert.equal(receipt.logs.length, 2);
  checkedEvent(receipt.logs[0], route.address, Intent.Publication.BatchID, "BatchRegistered");
  assert.equal(
    checkedEvent(
      receipt.logs[1],
      route.address,
      Intent.Publication.BatchID,
      "DAPublished",
      ordered.length,
    ).groupIndex,
    0,
  );
  assert.equal(tx.nonce, Number(before.nextNonce));
  assert.equal(tx.from.toLowerCase(), address.toLowerCase());
  assert.equal(receipt.status, "success");
  assert.equal(receipt.blockHash, Included.Block);
  assert.equal((await client.getBlock({ blockNumber: receipt.blockNumber })).hash, Included.Block);
  const execution = receipt.gasUsed * receipt.effectiveGasPrice;
  const blob = receipt.blobGasUsed * receipt.blobGasPrice;
  assert.equal(BigInt(Included.ExecutionFee), execution);
  assert.equal(BigInt(Included.ActualBlobWei), blob);
  assert.equal(
    await client.getBalance({ address }),
    BigInt(before.balanceWei) + value - execution - blob,
  );
  assert.equal(await client.getTransactionCount({ address, blockTag: "pending" }), tx.nonce + 1);
  const result = { hash, nonce: tx.nonce, execution, blob, block: receipt.blockHash };
  writeFileSync(join(dir, "result.json"), stringifyProtocolJSON(result));
  console.log(stringifyProtocolJSON(result));
}
