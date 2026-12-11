// Exercise DA authority and reconcile each execution block on a public Full node.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  renameSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { parseArgs } from "node:util";
import {
  concatHex,
  encodeFunctionData,
  keccak256,
  parseAbi,
  toHex,
  toRlp,
  zeroAddress,
} from "viem";
import { privateKeyToAccount } from "viem/accounts";
import {
  api,
  exportHistory,
  fixturePublishedL1,
  prepareFixture,
  publicNodes,
  start,
  stop,
  waitFor,
} from "../../tools/devnet/network.mjs";

const { values } = parseArgs({ options: { archive: { type: "string" } } });
const destination = values.archive && resolve(values.archive);
if (destination && existsSync(destination))
  throw Error("export destination already exists: " + destination);
if (destination) mkdirSync(dirname(destination), { recursive: true });
const root = mkdtempSync(join(tmpdir(), "metis-funds-"));
const stage = destination ? mkdtempSync(destination + ".tmp-") : root;
const archive = join(stage, "history");
const profile = JSON.parse(readFileSync("genesis/profile.json"));
const manifest = JSON.parse(readFileSync("spec/genesis/manifest.json"));
const {
  L2DARegistry: registry,
  L2DAFeeVault: vault,
  L2ExecutorRegistry: executor,
} = profile.SystemAddresses;
const abi = parseAbi([
  "function owner() view returns (address)",
  "function pendingOwner() view returns (address)",
  "function transferOwnership(address)",
  "function acceptOwnership()",
  "function withdraw(address,uint256)",
  "function setExecutor(address)",
  "function executor() view returns (address)",
]);
const data = (functionName, ...args) => encodeFunctionData({ abi, functionName, args });
const account = (id) => privateKeyToAccount(toHex(id, { size: 32 }));
const [payer, old, nominee, executorOwner] = [3, 6, 7, 8].map(account);
assert.equal(old.address, manifest.DAOwner);
assert.equal(executorOwner.address, manifest.ExecutorOwner);
const recipient = "0x000000000000000000000000000000000000abcd";
const daUnits = (input) => 128n + BigInt((input.length - 2) / 2);
const nonce = new Map([[payer, 1]]);
const expected = new Map();
const participants = [
  "relay-a",
  "relay-b",
  "archive",
  "sequencer-a",
  "sequencer-b",
  "validator",
  "full",
];
const nodeRPC = async (node, method, ...params) => {
  const reply = await api(root, node, "/", { jsonrpc: "2.0", id: 1, method, params });
  if (reply.error) throw Error(method + ": " + reply.error.message);
  return reply.result;
};
const rpc = (method, ...params) => nodeRPC("full", method, ...params);
const call = async (to, input, ref) =>
  "0x" + (await rpc("eth_call", { to, input }, ref)).slice(-40);
const balance = async (address, ref) => BigInt(await rpc("eth_getBalance", address, ref));
async function send(signer, to, input, value, status, withdrawn = 0n) {
  const next = nonce.get(signer) ?? 0;
  const raw = await signer.signTransaction({
    chainId: manifest.ChainID,
    type: "eip1559",
    nonce: next,
    to,
    data: input,
    value,
    gas: 1000000n,
    maxFeePerGas: 2000000000n,
    maxPriorityFeePerGas: 3n,
  });
  const estimate =
    signer === payer
      ? await nodeRPC("sequencer-a", "metis_estimateTransactionFees", signer.address, raw)
      : undefined;
  const hash = await rpc("eth_sendRawTransaction", raw);
  assert.equal(hash, keccak256(raw));
  nonce.set(signer, next + 1);
  const r = await waitFor(() => rpc("eth_getTransactionReceipt", hash), "receipt " + hash);
  assert.equal(Number(r.status), status, hash + " gasUsed=" + BigInt(r.gasUsed));
  if (estimate) {
    const parentHeight = Number(BigInt(estimate.height) - 1n);
    await waitFor(
      async () => (await api(root, "full", "/head")).H >= parentHeight,
      "quoted common parent",
    );
    assert.equal(
      (await api(root, "full", "/archive/" + parentHeight)).Head.BlockID,
      estimate.parentBlockId,
    );
    assert.equal(r.daFee, estimate.daFee);
    assert.equal(
      BigInt(estimate.requiredBalance),
      value + BigInt(estimate.executionFeeBudget) + BigInt(r.daFee),
    );
  }
  expected.set(hash, {
    withdrawn,
    input,
    incoming: to.toLowerCase() === vault.toLowerCase() && status === 1 ? value : 0n,
  });
  return { blockHash: r.blockHash, requireCanonical: true };
}
const scalar = (quantity) =>
  BigInt(quantity) === 0n
    ? "0x"
    : toHex(BigInt(quantity), { size: Math.ceil(BigInt(quantity).toString(16).length / 2) });
function receiptBytes(r) {
  const bytes = toRlp([
    scalar(r.status),
    scalar(r.cumulativeGasUsed),
    r.logsBloom,
    r.logs.map((l) => [l.address, l.topics, l.data]),
  ]);
  return BigInt(r.type) === 0n ? bytes : concatHex([scalar(r.type), bytes]);
}

async function run() {
  prepareFixture(root, "25190", true);
  for (const name of participants) await start(root, name);
  const { L1Source } = await waitFor(async () => {
    const status = await api(root, "full", "/status");
    return status.Head.H >= 3 && status;
  }, "full installed first live NORMAL");
  assert.equal(L1Source.ExecutionNumber, fixturePublishedL1.executionNumber);
  await waitFor(
    async () => (await api(root, "sequencer-a", "/head")).H >= 3,
    "sequencer-a installed first live NORMAL",
  );
  const livePrice = fixturePublishedL1.daGasPrice;
  assert.equal(Number(await rpc("eth_chainId")), manifest.ChainID);
  for (const who of [old, nominee, executorOwner])
    await send(payer, who.address, "0x", 5000000000000000n, 1);
  await send(payer, vault, "0x", 321n, 1);
  const transfer = await send(old, registry, data("transferOwnership", nominee.address), 0n, 1);
  const withdraw = data("withdraw", recipient, 100n);
  await send(nominee, vault, withdraw, 0n, 0);
  await send(old, vault, withdraw, 0n, 1, 100n);
  const accept = await send(nominee, registry, data("acceptOwnership"), 0n, 1);
  await send(old, vault, withdraw, 0n, 0);
  const fullAmount = (await balance(vault, "latest")) + daUnits(withdraw) * livePrice;
  const emptied = await send(
    nominee,
    vault,
    data("withdraw", recipient, fullAmount),
    0n,
    1,
    fullAmount,
  );
  assert.equal(await balance(vault, emptied), 0n);
  await send(nominee, executor, data("setExecutor", old.address), 0n, 0);
  const rotation = await send(executorOwner, executor, data("setExecutor", old.address), 0n, 1);
  await send(executorOwner, vault, withdraw, 0n, 0);
  const revoked = await send(executorOwner, executor, data("setExecutor", zeroAddress), 0n, 1);
  await send(old, executor, data("setExecutor", old.address), 0n, 0);
  const activated = await send(
    executorOwner,
    executor,
    data("setExecutor", executorOwner.address),
    0n,
    1,
  );
  assert.equal(await call(registry, data("owner"), transfer), old.address.toLowerCase());
  assert.equal(await call(registry, data("pendingOwner"), transfer), nominee.address.toLowerCase());
  assert.equal(await call(registry, data("owner"), accept), nominee.address.toLowerCase());
  assert.equal(await call(registry, data("pendingOwner"), accept), zeroAddress);
  for (const [ref, worker] of [
    [rotation, old.address],
    [revoked, zeroAddress],
    [activated, executorOwner.address],
  ]) {
    const record = await rpc("metis_getExecutor", ref);
    assert.equal(record.BlockHash, ref.blockHash);
    assert.equal(record.Registry.toLowerCase(), executor.toLowerCase());
    assert.equal(record.Owner.toLowerCase(), executorOwner.address.toLowerCase());
    assert.equal(record.PendingOwner, zeroAddress);
    assert.equal(record.Executor.toLowerCase(), worker.toLowerCase());
  }
  for (const [ref, owner, pendingOwner] of [
    [transfer, old.address, nominee.address],
    [accept, nominee.address, zeroAddress],
  ]) {
    const funds = await rpc("metis_getFeeVaults", ref);
    assert.equal(funds.BlockHash, ref.blockHash);
    assert.equal(funds.Owner.toLowerCase(), owner.toLowerCase());
    assert.equal(funds.PendingOwner.toLowerCase(), pendingOwner.toLowerCase());
    assert.equal(BigInt(funds.DAVaultBalanceWei), await balance(vault, ref));
    assert.equal(
      BigInt(funds.TreasuryBalanceWei),
      await balance(profile.SystemAddresses.L2Treasury, ref),
    );
  }
  const height = (await api(root, "full", "/head")).H;
  await exportHistory(root, "full", height, archive);
  let consumed = 0;
  for (let h = 1; h <= height; h++) {
    const b = await api(root, "full", "/archive/" + h);
    if (!b.Header) continue;
    const block = await rpc("eth_getBlockByHash", b.Head.ExecutionHash, true);
    const hashes = (await rpc("eth_getBlockByNumber", block.number, false)).transactions;
    assert.deepEqual(
      hashes,
      block.transactions.map((tx) => tx.hash),
    );
    let fees = 0n,
      paid = 0n,
      external = 0n,
      executionFees = 0n;
    const receipts = [];
    for (const tx of block.transactions) {
      assert.deepEqual(await rpc("eth_getTransactionByHash", tx.hash), tx);
      const r = await rpc("eth_getTransactionReceipt", tx.hash);
      receipts.push(receiptBytes(r));
      const row = expected.get(tx.hash);
      external += row?.incoming ?? 0n;
      executionFees += BigInt(r.gasUsed) * BigInt(block.baseFeePerGas);
      if (h > 2) {
        assert(row);
        consumed++;
        assert.equal(tx.input, row.input);
      }
      const units = daUnits(tx.input);
      assert.equal(BigInt(r.daGasUsed), units);
      if (h > 2) assert.equal(BigInt(r.daGasPrice), livePrice);
      const fee = units * BigInt(r.daGasPrice);
      assert.equal(BigInt(r.daFee), fee);
      assert.equal(
        BigInt(r.totalNetworkFee),
        BigInt(r.effectiveGasPrice) * BigInt(r.gasUsed) + fee,
      );
      fees += fee;
      const withdrawalLogs = r.logs.filter((l) => l.address.toLowerCase() === vault.toLowerCase());
      if (row?.withdrawn) {
        paid += row.withdrawn;
        assert.equal(withdrawalLogs.length, 1);
        const [log] = withdrawalLogs;
        assert.deepEqual(log.topics, [
          keccak256(toHex("Withdrawal(address,address,uint256)")),
          toHex(BigInt(tx.from), { size: 32 }),
          toHex(BigInt(recipient), { size: 32 }),
        ]);
        assert.equal(BigInt(log.data), row.withdrawn);
      } else assert.equal(withdrawalLogs.length, 0);
    }
    const before = toHex(BigInt(block.number) - 1n);
    assert.equal(
      (await balance(vault, block.number)) - (await balance(vault, before)),
      fees + external - paid,
    );
    assert.equal(
      (await balance(recipient, block.number)) - (await balance(recipient, before)),
      paid,
    );
    const { Flows, InstalledAt, CommonHead } = await rpc("metis_getFeeVaults", {
      blockHash: block.hash,
    });
    assert.deepEqual(InstalledAt, b.Head);
    assert.ok(CommonHead.H >= InstalledAt.H);
    assert.equal(BigInt(Flows.DAVault.Fees), fees);
    assert.equal(BigInt(Flows.DAVault.Withdrawals), paid);
    assert.equal(BigInt(Flows.DAVault.ExternalIn), external);
    assert.equal(BigInt(Flows.Treasury.Fees), executionFees);
    assert.equal(BigInt(Flows.DAVault.Closing), await balance(vault, block.number));
    writeFileSync(join(archive, h + ".receipts.json"), JSON.stringify(receipts));
  }
  assert.equal(consumed, expected.size);
  const unknown = toHex(1n, { size: 32 });
  assert.equal(await rpc("eth_getBlockByHash", unknown, false), null);
  assert.equal(await rpc("eth_getTransactionByHash", unknown), null);
  await assert.rejects(() => balance(vault, { blockHash: unknown }), /unknown execution block/);
  execFileSync(
    "go",
    [
      "run",
      "./cmd/metis-node",
      "replay",
      "signed",
      "--network",
      archive,
      "--records",
      archive,
      "--datadir",
      join(root, "replay"),
      "--through",
      String(height),
      "--expected-head",
      join(archive, "head.json"),
    ],
    { stdio: "inherit" },
  );
  execFileSync(
    "cargo",
    [
      "test",
      "--locked",
      "-p",
      "metis-protocol",
      "--test",
      "consensus",
      "funds_history",
      "--",
      "--ignored",
    ],
    { stdio: "inherit", env: { ...process.env, METIS_REPLAY_HISTORY_DIR: archive } },
  );
  console.log(
    JSON.stringify({
      height,
      transactions: consumed,
      withdrawnWei: (100n + fullAmount).toString(),
    }),
  );
}
const failures = [];
try {
  await run();
} catch (error) {
  failures.push(error);
}
const results = await Promise.allSettled(publicNodes.map((n) => stop(root, n)));
for (const result of results) if (result.status === "rejected") failures.push(result.reason);
try {
  if (failures.length) throw new AggregateError(failures, "Funds acceptance failed: " + root);
  if (destination) renameSync(archive, destination);
  rmSync(root, { recursive: true, force: true });
} finally {
  if (destination) rmSync(stage, { recursive: true, force: true });
}
