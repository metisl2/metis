// Replay browser-live receipts against the same deployment before shutdown.
import assert from "node:assert/strict";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  decodeFunctionData,
  erc20Abi,
  http,
  isAddressEqual,
  parseAbi,
  parseEventLogs,
  toFunctionSelector,
  toHex,
  zeroHash,
} from "viem";
import { bridgeStatus, messageStatusSlot } from "@metisl2/sdk/bridge";
import { prepareFromHistory } from "@metisl2/sdk/delivery";
import { contracts, decodeAcceptedOpening, encodeDelivery } from "@metisl2/sdk/static-execution";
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
const { l1, l2, assets, l1Origin, proof } = read("site/bridge-config.json").pairs[0];
const run = read("browser-transactions.json");
const { l1Vault } = read("bridge.json");
const events = parseAbi([
  "event MessageExecuted(bytes32 indexed messageID)",
  "event AssetCancelled(bytes32 indexed messageID,uint8 reason,uint64 cutoff)",
]);

const controls = parseAbi([
  "event MessageDisabled(bytes32 indexed messageID, bool disabled)",
  "event SendingPaused(bool paused)",
  "event DeliveryPaused(bool paused)",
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
  rehearsals = [],
  inboundFees = {},
  chargedOnEthereum = {},
  outboundFees = {};

async function receipt(chainId, hash, blockHash) {
  if (!receipts[hash]) {
    const client = clients.get(chainId);
    const tx = await client.getTransactionReceipt({ hash });
    assert.equal(tx.transactionHash, hash);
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
  const net = op.chainId === l1.chainId ? l1 : l2;
  const tx = await receipt(op.chainId, op.hash);
  // The wallet records the first inclusion. An Ethereum payload may
  // subsequently be replaced. Require the same signed call to be final
  // on both execution nodes before using a different receipt block.
  if (tx.blockHash !== op.block) {
    assert.equal(op.chainId, l1.chainId);
    const { el0, el1 } = read("sources.json");
    assert.notEqual(el0, el1);
    for (const url of [el0, el1]) {
      const client = createPublicClient({ transport: http(url) });
      const final = await client.getBlock({ blockTag: "finalized" });
      assert(final.number >= tx.blockNumber);
      const block = await client.getBlock({ blockNumber: tx.blockNumber });
      assert.equal(block.hash, tx.blockHash);
      assert.equal(block.transactions[tx.transactionIndex], op.hash);
    }
    console.log("Final inclusion", op.hash, op.block, tx.blockHash);
  }
  assert.deepEqual(parseEventLogs({ abi: events, logs: tx.logs }), []);
  const address = op.method === "pauseSending" ? net.outbox : net.dispatcher;
  const logs = tx.logs.filter((log) => isAddressEqual(log.address, address));
  const changes = parseEventLogs({ abi: controls, logs });
  assert.equal(changes.length, 1);
  if (op.messageID) {
    assert.equal(changes[0].eventName, "MessageDisabled");
    assert.deepEqual(changes[0].args, { messageID: op.messageID, disabled: op.enabled });
    await checkStatus(
      net,
      op.messageID,
      tx.blockHash,
      op.enabled ? bridgeStatus.disabled : bridgeStatus.none,
    );
  } else {
    assert.equal(
      changes[0].eventName,
      op.method === "pauseSending" ? "SendingPaused" : "DeliveryPaused",
    );
    assert.equal(changes[0].args.paused, op.enabled);
  }
}
for (const tx of run.receipts) await receipt(tx.chainId, tx.hash, tx.blockHash);

for (const entry of run.messages) {
  const { direction, messageID, sourceReceipt, targetReceipt, status } = entry;
  const inbound = direction === "e2m";
  const [from, to] = inbound ? [l1, l2] : [l2, l1];
  const source = await receipt(from.chainId, sourceReceipt);
  const target = clients.get(to.chainId);
  const route = {
    source: clients.get(from.chainId),
    target,
    direction,
    domain: from.instance.domain,
    capacity: BigInt(from.instance.capacity),
    fromBlock: BigInt(from.fromBlock),
    outbox: from.outbox,
    dispatcher: to.dispatcher,
    settlement: proof.settlement,
    l1Origin,
  };

  const msg = parseBridgeReceipt(source, from.outbox, {
    direction,
    domain: from.instance.domain,
  }).find((m) => m.messageID === messageID);
  assert.equal(msg.envelope, entry.envelope);
  assert.equal(msg.sourceNonce, BigInt(entry.sourceNonce));
  if (inbound) chargedOnEthereum[sourceReceipt] = msg.feeAmount;
  else outboundFees[sourceReceipt] = msg.feeAmount;
  if (!targetReceipt) {
    assert(inbound && msg.kind === "generic" && status === bridgeStatus.none);
    await checkStatus(to, messageID, entry.targetBlock, status);
    // A missing proof or a paused route must not pass as the failed target call.
    const expected = toFunctionSelector("CallFailed()");
    await assert.rejects(
      prepareFromHistory(route, msg.sourceNonce, {
        account: run.account,
        targetBlockHash: entry.targetBlock,
        expectedMessageID: messageID,
        requireAll: true,
      }),
      (error) => !!error.walk?.((cause) => cause.data === expected),
    );
    continue;
  }
  const delivery = await receipt(to.chainId, targetReceipt, entry.targetBlock);
  assert.equal(status, bridgeStatus.succeeded);
  const results = emitted(delivery, to.dispatcher, "MessageExecuted");
  assert.deepEqual(
    results.filter((e) => e.messageID === messageID),
    [{ messageID }],
  );
  await checkStatus(to, messageID, delivery.blockHash, status);

  // Replay a user's alternatives at the canonical parent of the actual delivery.
  // Only RPCs are available here. No index, mirror or worker is used to form a call.
  const targetBlockHash = (await target.getBlock({ blockHash: delivery.blockHash })).parentHash;
  const historical = { targetBlockHash, expectedMessageID: messageID };
  let signedRange;
  if (!inbound) {
    // Freeze the same Accepted record even if later heights also cover this withdrawal.
    const signed = await target.getTransaction({ hash: targetReceipt });
    const call = decodeFunctionData({ abi: contracts, data: signed.input });
    assert.equal(call.functionName, "executeMessages");
    const [ranges, floor, strict] = call.args;
    assert.equal(ranges.length, 1);
    assert.equal(floor, 0n);
    assert(strict);
    [signedRange] = ranges;
    if (signedRange.rootProof !== "0x") {
      const { height, acceptedID } = decodeAcceptedOpening(signedRange.rootProof);
      historical.anchor = { height, acceptedID };
    }
  }
  for (const action of msg.kind === "asset" ? ["execute", "cancel"] : ["execute"]) {
    const options =
      action === "cancel"
        ? { cancel: true, account: msg.asset.recipient }
        : {
            account: run.account,
            gasFloor: msg.kind === "generic" ? msg.generic.targetGas * 2n : 0n,
            requireAll: true,
          };
    const { transaction, identity, message } = await prepareFromHistory(route, msg.sourceNonce, {
      ...historical,
      ...options,
    });
    assert.equal(message.envelope, entry.envelope);
    assert(isAddressEqual(transaction.to, to.dispatcher));
    assert.equal(transaction.value, 0n);
    if (signedRange && action === "execute") {
      // A different transaction may have authenticated this root since signing.
      // Only the proof can disappear, and only with a cache entry at this parent.
      let expected = signedRange;
      if (signedRange.rootProof !== "0x") {
        const digest = await target.readContract({
          address: to.dispatcher,
          abi: contracts,
          functionName: "authenticatedRoots",
          args: [identity.rootGlobalCount, identity.root],
          blockHash: targetBlockHash,
          requireCanonical: true,
        });
        if (digest !== zeroHash) expected = { ...signedRange, rootProof: "0x" };
      }
      assert.equal(transaction.data, encodeDelivery(expected, options));
    }
    rehearsals.push({ messageID, targetBlockHash, action, options, identity, transaction });
  }

  if (inbound) inboundFees[targetReceipt] = (inboundFees[targetReceipt] ?? 0n) + msg.feeAmount;

  if (msg.kind !== "asset") continue;
  const { mappingCommitment, amount, recipient: owner } = msg.asset;

  const { symbol } = assets.find((a) => a.mappingCommitment === mappingCommitment);
  const block = delivery.blockNumber;
  const [l1Token, l2Asset, assetType] = await target.readContract({
    address: to.registry,
    abi: assetRouteABI,
    functionName: "route",
    args: [mappingCommitment],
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
          address: inbound ? l2Asset : l1Token,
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
for (const hash of Object.keys(inboundFees)) {
  const tx = receipts[hash];
  assert(isAddressEqual(tx.from, worker));
  const execution = tx.gasUsed * tx.effectiveGasPrice;
  const da = BigInt(tx.daFee);
  assert.equal(execution + da, BigInt(tx.totalNetworkFee));
  costs.execution += execution;
  costs.da += da;
}
// Earlier wallet sessions may already have paid the Vault. Include undelivered
// calls, and bound the balance comparison to this session's source receipts.
const ethereum = clients.get(l1.chainId);
function feeBlocks(fees) {
  return Object.keys(fees)
    .map((hash) => receipts[hash].blockNumber)
    .sort((a, b) => Number(a - b));
}
const chargedBlocks = feeBlocks(chargedOnEthereum);
const from = chargedBlocks[0] - 1n;
const through = chargedBlocks.at(-1);
const before = await ethereum.getBalance({ address: l1Vault, blockNumber: from });
const after = await ethereum.getBalance({ address: l1Vault, blockNumber: through });
const total = Object.values(chargedOnEthereum).reduce((a, b) => a + b, 0n);
assert.equal(after - before, total);
const vault = { from, through, before, after, total };
const operations = {};
const metis = clients.get(l2.chainId);
for (const [hash, fee] of Object.entries(outboundFees)) {
  const { blockHash, blockNumber } = receipts[hash];
  if (!operations[blockHash]) {
    const summary = await metis.request({
      method: "metis_getFeeVaults",
      params: [toHex(blockNumber)],
    });
    assert.equal(summary.BlockHash, blockHash);
    const flow = summary.Flows.OperationsVault;
    assert.equal(
      BigInt(flow.Opening) +
        BigInt(flow.BridgeFees) +
        BigInt(flow.DAFeeWei) +
        BigInt(flow.ExternalIn) -
        BigInt(flow.Withdrawals),
      BigInt(flow.Closing),
    );
    assert.equal(BigInt(summary.OperationsVaultBalanceWei), BigInt(flow.Closing));
    operations[blockHash] = { flow, fees: 0n };
  }
  operations[blockHash].fees += fee;
}
for (const { flow, fees } of Object.values(operations)) assert.equal(BigInt(flow.BridgeFees), fees);

const blocks = feeBlocks(inboundFees);
const workerBalance = (blockNumber) =>
  clients.get(l2.chainId).getBalance({ address: worker, blockNumber });
costs.before = await workerBalance(blocks[0] - 1n);
costs.after = await workerBalance(blocks.at(-1));
// The local worker is also a sequencer beneficiary. Credit every priority
// fee paid to it during the balance interval, including unrelated calls.
costs.tips = 0n;
for (let blockNumber = blocks[0]; blockNumber <= blocks.at(-1); blockNumber++) {
  const block = await metis.getBlock({ blockNumber });
  if (!isAddressEqual(block.miner, worker)) continue;
  for (const hash of block.transactions) {
    const tx = await metis.getTransactionReceipt({ hash });
    assert.equal(tx.blockHash, block.hash);
    costs.tips += tx.gasUsed * (tx.effectiveGasPrice - block.baseFeePerGas);
  }
}
assert.equal(costs.before + costs.tips - costs.after, costs.execution + costs.da);
assert.equal(checks.length, 13);
assert.equal(balances.length, 6);
assert.equal(rehearsals.length, 14);
mkdirSync(output, { recursive: true });
save("receipts.json", receipts);
save("balances.json", balances);
save("ts-status.json", checks);
save("history-rehearsals.json", rehearsals);
save("fees.json", { vault, chargedOnEthereum, inboundFees, outboundFees, operations, costs });
console.log({
  receipts: Object.keys(receipts).length,
  checks: checks.length,
  rehearsals: rehearsals.length,
  balances: balances.length,
  costs,
  vault,
  inboundFees,
  outboundFees,
});
