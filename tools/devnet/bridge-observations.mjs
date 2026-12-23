// Replay browser-live receipts against the same deployment before shutdown.
import assert from "node:assert/strict";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  erc20Abi,
  http,
  isAddressEqual,
  parseAbi,
  parseEventLogs,
  toHex,
} from "viem";
import { bridgeStatus, messageStatusSlot } from "@metisl2/sdk/bridge";
import {
  assetRouteABI,
  isNativePrincipal,
  parseBridgeReceipt,
  readMessageStatus,
} from "@metisl2/sdk/wallet";

const work = process.env.METIS_BRIDGE_WORK ?? "build/bridge-devnet";
const read = (name) => JSON.parse(readFileSync(join(work, name)));
const output = join(work, "message-observations");
const save = (name, value) =>
  writeFileSync(
    join(output, name),
    JSON.stringify(value, (_, v) => (typeof v === "bigint" ? v.toString() : v), 2) + "\n",
  );
const { l1, l2, assets } = read("site/bridge-config.json").pairs[0];
const run = read("browser-transactions.json");
const { L2FeeLedger } = JSON.parse(readFileSync("spec/protocol/v1.json")).SystemAddresses;
const events = parseAbi([
  "event BridgeFeeCollected(bytes32 indexed messageId, uint256 amountWei)",
  "event ExecutorFeeAccrued(uint256 amountWei)",
  "event MessageExecuted(bytes32 indexed messageID, uint8 status)",
]);
const clients = new Map(
  [l1, l2].map((net) => [
    net.chainId,
    createPublicClient({ transport: http(net.rpc), cacheTime: 0 }),
  ]),
);
const receipts = {},
  balances = [],
  checks = [],
  inboundFees = {},
  outboundFees = {};

async function receipt(chainId, hash, blockHash) {
  if (!receipts[hash]) {
    const client = clients.get(chainId);
    const tx = await client.getTransactionReceipt({ hash });
    assert.equal(tx.status, "success");
    const block = await client.getBlock({ blockNumber: tx.blockNumber });
    assert.equal(block.hash, tx.blockHash);
    receipts[hash] = tx;
  }
  if (blockHash) assert.equal(receipts[hash].blockHash, blockHash);
  return receipts[hash];
}
async function checkStatus(to, id, block, status) {
  const target = clients.get(to.chainId);
  const slot = messageStatusSlot(id);
  assert.equal(await readMessageStatus({ target, to }, id, block), status);
  const raw = await target.getStorageAt({
    address: to.dispatcher,
    slot,
    blockHash: block,
    requireCanonical: true,
  });
  assert.equal(raw, toHex(status, { size: 32 }));
  checks.push({ chain: to.chainId, id, block, slot, status });
}
function emitted(tx, address, eventName) {
  const logs = tx.logs.filter((log) => isAddressEqual(log.address, address));
  return parseEventLogs({ abi: events, eventName, logs }).map((event) => event.args);
}

for (const op of run.operations) {
  const tx = await receipt(op.chainId, op.hash, op.block);
  assert.deepEqual(parseEventLogs({ abi: events, logs: tx.logs }), []);
  if (op.messageID)
    await checkStatus(
      op.chainId === l1.chainId ? l1 : l2,
      op.messageID,
      op.block,
      op.enabled ? bridgeStatus.disabled : bridgeStatus.none,
    );
}
for (const tx of run.receipts) await receipt(tx.chainId, tx.hash, tx.blockHash);

for (const entry of run.messages) {
  const { direction, messageID, sourceReceipt, targetReceipt, status } = entry;
  const inbound = direction === "e2m";
  const [from, to] = inbound ? [l1, l2] : [l2, l1];
  const source = await receipt(from.chainId, sourceReceipt);
  const delivery = await receipt(to.chainId, targetReceipt);
  const msg = parseBridgeReceipt(source, from.outbox, {
    direction,
    domain: from.instance.domain,
  }).find((m) => m.messageID === messageID);
  assert.equal(msg.envelope, entry.envelope);
  const results = emitted(delivery, to.dispatcher, "MessageExecuted");
  assert.deepEqual(
    results.filter((e) => e.messageID === messageID),
    [{ messageID, status }],
  );
  await checkStatus(to, messageID, delivery.blockHash, status);

  if (inbound) {
    inboundFees[targetReceipt] = (inboundFees[targetReceipt] ?? 0n) + msg.fee.amountWei;
  } else {
    assert.deepEqual(emitted(source, from.outbox, "BridgeFeeCollected"), [
      { messageId: messageID, amountWei: msg.fee.amountWei },
    ]);
    outboundFees[sourceReceipt] = msg.fee.amountWei;
  }
  if (msg.kind !== "asset") continue;
  const { assetId, mappingVersion, amount, recipient: owner } = msg.asset;
  const { symbol } = assets.find((a) => a.assetId === assetId);
  const target = clients.get(to.chainId);
  const block = delivery.blockNumber;
  const { token, assetType } = await target.readContract({
    address: to.registry,
    abi: assetRouteABI,
    functionName: "route",
    args: [assetId, mappingVersion],
    blockNumber: block,
  });
  // On the destination, the native principal is the reverse route's source currency.
  const native = isNativePrincipal(inbound ? "m2e" : "e2m", assetType);
  const balance = (blockNumber) =>
    native
      ? target.getBalance({ address: owner, blockNumber })
      : target.readContract({
          abi: erc20Abi,
          functionName: "balanceOf",
          args: [owner],
          address: token,
          blockNumber,
        });
  const before = await balance(block - 1n),
    after = await balance(block);
  assert.equal(after - before, amount);
  balances.push({ chain: to.chainId, symbol, owner, amount, before, after, block });
}
// This fresh deployment has one worker. Count each network debit once even for a batch.
const worker = read("worker.json").Domain.Sender;
const costs = { execution: 0n, da: 0n };
for (const [hash, expected] of Object.entries(inboundFees)) {
  const tx = receipts[hash];
  assert(isAddressEqual(tx.from, worker));
  const execution = tx.gasUsed * tx.effectiveGasPrice;
  const da = BigInt(tx.daFee);
  assert.equal(execution + da, BigInt(tx.totalNetworkFee));
  costs.execution += execution;
  costs.da += da;
  const accruals = emitted(tx, L2FeeLedger, "ExecutorFeeAccrued");
  assert.equal(
    accruals.reduce((sum, event) => sum + event.amountWei, 0n),
    expected,
  );
}
const blocks = Object.keys(inboundFees)
  .map((hash) => receipts[hash].blockNumber)
  .sort((a, b) => Number(a - b));
const workerBalance = (blockNumber) =>
  clients.get(l2.chainId).getBalance({ address: worker, blockNumber });
costs.before = await workerBalance(blocks[0] - 1n);
costs.after = await workerBalance(blocks.at(-1));
assert.equal(costs.before - costs.after, costs.execution + costs.da);
assert.equal(checks.length, 13);
assert.equal(balances.length, 6);
mkdirSync(output, { recursive: true });
save("receipts.json", receipts);
save("balances.json", balances);
save("ts-status.json", checks);
save("fees.json", { inboundFees, outboundFees, costs });
console.log({
  receipts: Object.keys(receipts).length,
  checks: checks.length,
  balances: balances.length,
  costs,
  inboundFees,
  outboundFees,
});
