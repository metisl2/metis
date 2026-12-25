// Cross-check the signed Ethereum calls from the controlled lifecycle against
// both execution clients. Access-list counts refer to a whole Amsterdam block.
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  decodeFunctionData,
  http,
  isAddressEqual,
  keccak256,
  parseTransaction,
  size,
} from "viem";
const [work] = process.argv.slice(2);
const json = (path) => JSON.parse(readFileSync(path));
const load = (name) => json(join(work, name + ".json"));
const { contracts } = load("bridge-deployment/addresses");
const { el0, el1 } = load("sources");
const clients = [el0, el1].map((url) => createPublicClient({ transport: http(url) }));
const ids = await Promise.all(clients.map((c) => c.getChainId()));
assert.deepEqual(ids, [754157, 754157]);
const checkpoint = load("bridge-deployment/plan").config.genesisHash;
for (const c of clients) assert.equal((await c.getBlock({ blockNumber: 0n })).hash, checkpoint);
const methods = json("contracts/out/Bridge.sol/IL1Dispatcher.json").abi;
const sends = json("contracts/out/Bridge.sol/IL1Outbox.json").abi;

async function measure(hash, expected) {
  const [receipt, raw] = await Promise.all([
    clients[0].getTransactionReceipt({ hash }),
    clients[1].request({ method: "eth_getRawTransactionByHash", params: [hash] }),
  ]);
  assert.equal(receipt.status, "success");
  assert.equal(keccak256(raw), hash);
  const tx = parseTransaction(raw);
  const send = expected?.startsWith("send");
  const target = send ? contracts.Hub.address : contracts.Dispatcher.address;
  assert.ok(isAddressEqual(tx.to, target));
  const { functionName, args } = decodeFunctionData({ abi: send ? sends : methods, data: tx.data });
  const method = functionName;
  if (expected) assert.equal(method, expected);
  const ranges = method === "executeMessages" ? args[0] : method === "cancelAsset" ? [args[0]] : [];
  const { blockHash, blockNumber, transactionIndex } = receipt;
  const [block, access] = await Promise.all([
    clients[1].getBlock({ blockNumber }),
    clients[0].request({ method: "eth_getBlockAccessList", params: [blockHash] }),
  ]);
  assert.equal(block.hash, blockHash);
  assert.equal(block.transactions[transactionIndex], hash);
  const slots = (key) => access.reduce((n, a) => n + a[key].length, 0);
  return {
    hash,
    blockHash,
    height: Number(blockNumber),
    transactionIndex,
    target,
    method,
    calldata: size(tx.data),
    signed: size(raw),
    gasUsed: Number(receipt.gasUsed),
    logs: receipt.logs.length,
    ...(!ranges.length
      ? {}
      : {
          ranges: ranges.map((r) => ({
            messages: r.messages.length,
            proofBytes: size(r.rootProof),
            auxiliaryHashes: r.auxiliaryHashes.length,
          })),
        }),
    blockAccounts: access.length,
    blockReadOnlySlots: slots("storageReads"),
    blockChangedSlots: slots("storageChanges"),
  };
}
const rows = [];
if (existsSync(join(work, "l1-send.json"))) {
  const send = load("l1-send");
  const wallet = load("static-wallet-result");
  assert.equal(wallet.execution, send.m2eExecution);
  rows.push(await measure(send.transaction, "sendGeneric"));
  for (const role of ["execution", "cached"]) {
    const r = await measure(wallet[role], "executeMessages");
    assert.equal(r.gasUsed, Number(wallet.gasUsed[role]));
    if (role === "cached") assert.equal(r.logs, 0);
    rows.push(r);
  }
} else {
  for (const { hash } of load("asset-locked").sends) rows.push(await measure(hash, "sendAsset"));
  // Capture the principal moves as well as the cancellation at the
  // end of the run. A receipt can contain several terminal events.
  const terminal = load("asset-l1-terminal");
  const last = await measure(terminal.transaction, "executeMessages");
  const events = methods.filter(
    (e) =>
      e.type === "event" &&
      ["MessageExecuted", "AssetCancelled", "PrincipalRefunded"].includes(e.name),
  );
  const logs = await clients[0].getLogs({
    address: contracts.Dispatcher.address,
    events,
    fromBlock: BigInt(rows[0].height),
    toBlock: BigInt(last.height),
    strict: true,
  });
  const observed = new Map();
  for (const log of logs) {
    if (!observed.has(log.transactionHash)) observed.set(log.transactionHash, []);
    observed
      .get(log.transactionHash)
      .push({ event: log.eventName, id: log.args.messageId, logIndex: log.logIndex });
  }
  const result = load("asset-result");
  for (const [event, id] of [
    ["PrincipalRefunded", result.refundedMessage],
    ["AssetCancelled", result.restoredMessage],
  ]) {
    assert.equal(
      logs.filter((log) => log.eventName === event && log.args.messageId === id).length,
      1,
    );
  }
  for (const [hash, events] of observed) {
    const r = hash === last.hash ? last : await measure(hash);
    rows.push({ ...r, events });
  }
  assert(observed.has(last.hash));
  const replay = await measure(terminal.replay, "executeMessages");
  assert.equal(replay.logs, 0);
  assert.deepEqual(replay.ranges, last.ranges);
  const calls = await Promise.all(
    [last, replay].map(({ hash }) => clients[0].getTransaction({ hash })),
  );
  assert.equal(calls[0].input, calls[1].input);
  rows.push(replay);
}
console.log(JSON.stringify({ genesisHash: checkpoint, rows }, null, 2));
