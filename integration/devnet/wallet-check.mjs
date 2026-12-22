// Exercise a local-signing wallet against a public Full node.
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { parseArgs } from "node:util";
import { join } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  encodeAbiParameters,
  encodeFunctionData,
  erc20Abi,
  http,
  keccak256,
  toHex,
  toRlp,
} from "viem";
import { privateKeyToAccount } from "viem/accounts";
import {
  api,
  exportHistory,
  fixturePublishedL1,
  prepareFixture,
  start,
  stop,
  waitFor,
} from "../../tools/devnet/network.mjs";

const { values } = parseArgs({ options: { archive: { type: "string" } } });
const root = mkdtempSync(join(tmpdir(), "metis-wallet-"));
const participants = [
  "relay-a",
  "relay-b",
  "archive",
  "sequencer-a",
  "sequencer-b",
  "validator",
  "full",
];
const json = (file) => JSON.parse(readFileSync(file, "utf8"));
const { ChainID, LiquidRecipient } = json("spec/genesis/manifest.json");
const { L2ETH: token, L2OperationsVault: vault } = json("spec/protocol/v1.json").SystemAddresses;
const runtime = json("contracts/out/L2ETH.sol/L2ETH.json").deployedBytecode.object;
const account = privateKeyToAccount(toHex(3, { size: 32 }));
assert.equal(account.address.toLowerCase(), LiquidRecipient.toLowerCase());

// Reconstruct the EIP-7928 RLP from the public JSON fields with viem.
function encodeAccessList(accounts) {
  const integer = (quantity) => {
    const value = BigInt(quantity);
    assert.equal(quantity, toHex(value));
    return value === 0n ? "0x" : quantity;
  };
  const word = (value) => {
    assert.match(value, /^0x[0-9a-f]{64}$/);
    return integer(toHex(BigInt(value)));
  };
  const quantities = (changes) =>
    changes.map(({ index, value }) => [integer(index), integer(value)]);
  return toRlp(
    accounts.map((entry) => [
      entry.address,
      entry.storageChanges.map(({ key, changes }) => [
        word(key),
        changes.map(({ index, value }) => [integer(index), word(value)]),
      ]),
      entry.storageReads.map(word),
      quantities(entry.balanceChanges),
      quantities(entry.nonceChanges),
      entry.codeChanges.map(({ index, code }) => [integer(index), code]),
    ]),
  );
}

async function run() {
  prepareFixture(root, "25490", true);
  for (const name of participants) await start(root, name);
  // The shared wallet witness replays both approvals at H8/E7.
  const parentHeight = values.archive ? 7 : 3;
  const { L1Source } = await waitFor(async () => {
    const status = await api(root, "full", "/status");
    return status.Head.H >= parentHeight && status;
  }, "first live NORMAL");
  assert.equal(L1Source.ExecutionNumber, fixturePublishedL1.executionNumber);
  // Pause signing so both submissions exercise pending nonce even on a fast network.
  await stop(root, "validator");
  const { RPC } = json(join(root, "full", "network.json"));
  const url = "http://127.0.0.1:" + RPC.HTTPPort;
  const chain = defineChain({
    id: ChainID,
    name: "Metis Devnet",
    nativeCurrency: { name: "Ether", symbol: "ETH", decimals: 18 },
    rpcUrls: { default: { http: [url] } },
  });
  const client = createPublicClient({ chain, transport: http(url), cacheTime: 0 });
  const wallet = createWalletClient({ chain, account, transport: http(url) });
  const request = (method, ...params) => client.request({ method, params });
  const traceConfig = { tracer: "callTracer", tracerConfig: { withLog: true } };
  assert.equal(await client.getChainId(), chain.id);
  const nativeHead = await client.request({ method: "metis_getCommonHead" });
  const installedHead = (await api(root, "full", "/committed/" + nativeHead.H)).Head;
  assert.deepEqual(nativeHead, { ...installedHead, height: toHex(installedHead.H) });
  const signed = await client.request({
    method: "metis_getSignedRecord",
    params: [toHex(nativeHead.H)],
  });
  const archive = await api(root, "full", "/archive/" + nativeHead.H);
  assert.equal(signed, "0x" + Buffer.from(archive.Record, "base64").toString("hex"));
  const empty = await client.getBlock({ blockNumber: BigInt(nativeHead.E) });
  assert.deepEqual(empty.transactions, []);
  assert.deepEqual(await request("debug_traceBlockByHash", empty.hash, traceConfig), []);
  await assert.rejects(
    request("debug_traceBlockByHash", empty.hash, {
      tracer: "callTracer",
      tracerConfig: { withLog: 1 },
    }),
    /cannot unmarshal number/,
  );
  const before = { blockHash: empty.hash, requireCanonical: true };
  const initialNonce = await client.getTransactionCount({ address: account.address, ...before });
  const spends = [17n, 29n];
  // OpenZeppelin ERC20 keeps _allowances[owner][spender] at mapping slot 1.
  const mappingSlot = (address, slot) =>
    keccak256(encodeAbiParameters([{ type: "address" }, { type: "bytes32" }], [address, slot]));
  const ownerSlot = mappingSlot(account.address, toHex(1, { size: 32 }));
  const rows = [];
  for (const [i, amount] of spends.entries()) {
    const spender = toHex(i + 1, { size: 20 });
    const args = [spender, amount];
    const input = encodeFunctionData({ abi: erc20Abi, functionName: "approve", args });
    const hash = await wallet.writeContract({
      abi: erc20Abi,
      address: token,
      functionName: "approve",
      args,
    });
    assert.equal(
      await client.getTransactionCount({ address: account.address, blockTag: "pending" }),
      initialNonce + i + 1,
    );
    const envelope = await request("eth_getRawTransactionByHash", hash);
    assert.equal(keccak256(envelope), hash);
    rows.push({ hash, input, spender, slot: mappingSlot(spender, ownerSlot), amount, envelope });
  }
  assert.equal(await client.getTransactionCount({ address: account.address }), initialNonce);
  await start(root, "validator");
  let totalDA = 0n;
  let totalFee = 0n;
  for (const [i, row] of rows.entries()) {
    const receipt = await client.waitForTransactionReceipt({
      hash: row.hash,
      pollingInterval: 200,
      timeout: 90_000,
    });
    assert.equal(receipt.status, "success");
    if (values.archive) assert.equal(receipt.blockNumber, 7n, "wallet fixture approval height");
    const tx = await client.getTransaction({ hash: row.hash });
    assert.equal(tx.type, "eip1559");
    assert.equal(tx.input, row.input);
    assert.equal(tx.nonce, initialNonce + i);
    const raw = await client.request({ method: "eth_getTransactionReceipt", params: [row.hash] });
    const index = raw.transactionIndex;
    const header = await request("eth_getBlockByHash", raw.blockHash, false);
    const rawBAL = await request("eth_getBlockAccessListRaw", raw.blockHash);
    assert.equal(keccak256(rawBAL), header.blockAccessListHash);
    assert.equal(await request("eth_getBlockAccessListRaw", raw.blockNumber), rawBAL);
    const accessList = await request("eth_getBlockAccessList", {
      blockHash: raw.blockHash,
      requireCanonical: true,
    });
    assert.equal(encodeAccessList(accessList), rawBAL);
    const accessIndex = toHex(BigInt(index) + 1n);
    const tokenAccess = accessList.find((entry) => entry.address === token.toLowerCase());
    const allowance = tokenAccess.storageChanges.find((slot) => slot.key === row.slot);
    assert.deepEqual(
      allowance.changes.find((change) => change.index === accessIndex),
      { index: accessIndex, value: toHex(row.amount, { size: 32 }) },
    );
    const senderAccess = accessList.find(
      (entry) => entry.address === account.address.toLowerCase(),
    );
    assert.deepEqual(
      senderAccess.nonceChanges.find((change) => change.index === accessIndex),
      { index: accessIndex, value: toHex(tx.nonce + 1) },
    );
    const vaultAccess = accessList.find((entry) => entry.address === vault.toLowerCase());
    assert.equal(
      vaultAccess.balanceChanges.at(-1).value,
      toHex(
        await client.getBalance({
          address: vault,
          blockHash: raw.blockHash,
          requireCanonical: true,
        }),
      ),
    );
    const byHash = await request("eth_getTransactionByBlockHashAndIndex", raw.blockHash, index);
    assert.deepEqual(
      await request("eth_getTransactionByBlockNumberAndIndex", raw.blockNumber, index),
      byHash,
    );
    assert.equal(byHash.hash, row.hash);
    const all = await request("eth_getBlockReceipts", raw.blockHash);
    assert.deepEqual(all[Number(index)], raw);
    const count = await request("eth_getBlockTransactionCountByHash", raw.blockHash);
    assert.equal(await request("eth_getBlockTransactionCountByNumber", raw.blockNumber), count);
    assert.equal(Number(count), all.length);
    assert.equal(
      await request("eth_getTransactionByBlockHashAndIndex", raw.blockHash, count),
      null,
    );
    const frame = await request("debug_traceTransaction", row.hash, traceConfig);
    assert.equal(frame.from.toLowerCase(), account.address.toLowerCase());
    assert.equal(frame.to.toLowerCase(), token.toLowerCase());
    assert.equal(frame.input, row.input);
    assert.equal(frame.gasUsed, raw.gasUsed);
    assert.equal(frame.logs.length, 1);
    assert.deepEqual(frame.logs[0].topics, raw.logs[0].topics);
    assert.equal(frame.logs[0].data, raw.logs[0].data);
    const steps = await request("debug_traceTransaction", row.hash, {
      disableStack: true,
      disableStorage: true,
    });
    assert.equal(steps.failed, false);
    assert.equal(steps.gas, Number(raw.gasUsed));
    assert.equal(steps.regularGasUsed, Number(frame.regularGasUsed));
    assert.equal(steps.stateGasUsed, Number(frame.stateGasUsed));
    assert.equal(steps.gasRefund, Number(frame.gasRefund));
    assert.ok(steps.stateGasUsed > 0);
    assert.ok(steps.structLogs.some((step) => step.op === "SSTORE" && step.stateGasCost > 0));
    assert.ok(steps.structLogs.some((step) => step.op === "LOG3"));
    const units = 128n + BigInt((row.input.length - 2) / 2);
    const fee = units * fixturePublishedL1.daGasPrice;
    assert.equal(BigInt(raw.daGasUsed), units);
    assert.equal(BigInt(raw.daGasPrice), fixturePublishedL1.daGasPrice);
    assert.equal(BigInt(raw.daFee), fee);
    const networkFee = receipt.gasUsed * receipt.effectiveGasPrice + fee;
    assert.equal(BigInt(raw.totalNetworkFee), networkFee);
    totalDA += fee;
    totalFee += networkFee;
    // The wallet can also be the winning sequencer and receive this block's tips.
    const block = await client.getBlock({ blockHash: receipt.blockHash });
    const tipCredit =
      block.miner.toLowerCase() === account.address.toLowerCase()
        ? receipt.gasUsed * (receipt.effectiveGasPrice - block.baseFeePerGas)
        : 0n;
    Object.assign(row, {
      receipt,
      frame,
      rawLogs: raw.logs,
      daFee: fee,
      balanceCost: networkFee - tipCredit,
    });
  }
  const approval = keccak256(toHex("Approval(address,address,uint256)"));
  const ownerTopic = toHex(BigInt(account.address), { size: 32 });
  const spenders = spends.map((_, i) => toHex(i + 1, { size: 32 }));
  const logs = (filter) => client.request({ method: "eth_getLogs", params: [filter] });
  const range = {
    fromBlock: toHex(rows[0].receipt.blockNumber),
    toBlock: toHex(rows[1].receipt.blockNumber),
  };
  const expectedLogs = rows.flatMap((row, i) => {
    assert.equal(row.rawLogs.length, 1);
    const [log] = row.rawLogs;
    assert.deepEqual(log.topics, [approval, ownerTopic, spenders[i]]);
    assert.equal(log.data, toHex(row.amount, { size: 32 }));
    return row.rawLogs;
  });
  assert.deepEqual(
    await logs({ ...range, address: [vault, token], topics: [approval, null, spenders] }),
    expectedLogs,
  );
  for (const [i, row] of rows.entries()) {
    assert.deepEqual(
      await logs({
        blockHash: row.receipt.blockHash,
        address: token,
        topics: [approval, ownerTopic, spenders[i]],
      }),
      row.rawLogs,
    );
  }
  assert.deepEqual(await logs({ ...range, address: vault, topics: [approval] }), []);
  // Read each inclusion block as a whole: both calls can land in one NORMAL.
  const readState = async (ref) => ({
    code: await client.getCode({ address: token, ...ref }),
    allowances: await Promise.all(
      rows.map(({ slot }) => client.getStorageAt({ address: token, slot, ...ref })),
    ),
    nonce: await client.getTransactionCount({ address: account.address, ...ref }),
    balance: await client.getBalance({ address: account.address, ...ref }),
    vaultBalance: await client.getBalance({ address: vault, ...ref }),
  });
  const initial = await readState(before);
  assert.equal(initial.code, runtime);
  assert.deepEqual(
    initial.allowances,
    spends.map(() => toHex(0n, { size: 32 })),
  );
  assert.equal(initial.nonce, initialNonce);
  const snapshots = new Map([[before.blockHash, initial]]);
  for (const { receipt } of rows) {
    if (snapshots.has(receipt.blockHash)) continue;
    const state = await readState({ blockHash: receipt.blockHash, requireCanonical: true });
    const included = rows.filter((row) => row.receipt.blockNumber <= receipt.blockNumber);
    const da = included.reduce((sum, row) => sum + row.daFee, 0n);
    const balanceCost = included.reduce((sum, row) => sum + row.balanceCost, 0n);
    assert.deepEqual(state, {
      code: runtime,
      allowances: rows.map((row) => toHex(included.includes(row) ? row.amount : 0n, { size: 32 })),
      nonce: initialNonce + included.length,
      balance: initial.balance - balanceCost,
      vaultBalance: initial.vaultBalance + da,
    });
    snapshots.set(receipt.blockHash, state);
  }
  const observedHeight = await client.getBlockNumber();
  await waitFor(
    async () => (await client.getBlockNumber()) > observedHeight,
    "successor execution block",
  );
  for (const [blockHash, expected] of snapshots) {
    const ref = { blockHash, requireCanonical: true };
    assert.deepEqual(await readState(ref), expected);
    const proof = await client.request({
      method: "eth_getProof",
      params: [token, rows.map((row) => row.slot), ref],
    });
    assert.deepEqual(
      proof.storageProof.map((entry) => entry.key),
      rows.map((row) => row.slot),
    );
    assert.deepEqual(
      proof.storageProof.map((entry) => BigInt(entry.value)),
      expected.allowances.map(BigInt),
    );
    assert.equal(proof.codeHash, keccak256(runtime));
  }
  // Exercise Blockscout's block-by-number tracing pattern in an HTTP batch,
  // alongside the hash form, on nodes that installed history independently.
  const blocks = new Map(rows.map(({ receipt }) => [receipt.blockHash, receipt.blockNumber]));
  const batch = [...blocks].flatMap(([hash, number], i) => [
    {
      jsonrpc: "2.0",
      id: 2 * i + 1,
      method: "debug_traceBlockByNumber",
      params: [toHex(number), traceConfig],
    },
    {
      jsonrpc: "2.0",
      id: 2 * i + 2,
      method: "debug_traceBlockByHash",
      params: [hash, traceConfig],
    },
  ]);
  for (const name of ["full", "archive"]) {
    await waitFor(
      async () => BigInt((await api(root, name, "/head")).E) >= rows.at(-1).receipt.blockNumber,
      name + " installation of the wallet transactions",
    );
    const responses = await api(root, name, "/", batch);
    assert.equal(responses.length, batch.length);
    const byID = new Map(responses.map((response) => [response.id, response]));
    for (const [i, [hash]] of [...blocks].entries()) {
      const { result, error } = byID.get(2 * i + 1);
      assert.equal(error, undefined);
      assert.deepEqual(byID.get(2 * i + 2).result, result);
      for (const row of rows.filter(({ receipt }) => receipt.blockHash === hash)) {
        assert.deepEqual(result[row.receipt.transactionIndex], {
          txHash: row.hash,
          result: row.frame,
        });
      }
    }
    const { RPC } = json(join(root, name, "network.json"));
    const endpoint = createPublicClient({
      chain,
      transport: http("http://127.0.0.1:" + RPC.HTTPPort),
    });
    const query = (method, ...params) => endpoint.request({ method, params });
    assert.equal(await query("net_version"), String(chain.id));
    assert.match(await query("web3_clientVersion"), /^Metis\//);
    for (const row of rows) {
      const { blockHash, blockNumber, transactionIndex } = row.receipt;
      const index = toHex(transactionIndex);
      assert.equal(await query("eth_getRawTransactionByHash", row.hash), row.envelope);
      assert.equal(
        await query("eth_getRawTransactionByBlockHashAndIndex", blockHash, index),
        row.envelope,
      );
      assert.equal(
        await query("eth_getRawTransactionByBlockNumberAndIndex", toHex(blockNumber), index),
        row.envelope,
      );
      const allow = {
        to: token,
        data: encodeFunctionData({
          abi: erc20Abi,
          functionName: "allowance",
          args: [account.address, row.spender],
        }),
      };
      const simulation = await query("debug_traceCall", allow, blockHash, traceConfig);
      assert.equal(BigInt(simulation.output), row.amount);
      const access = await query("eth_createAccessList", allow, {
        blockHash,
        requireCanonical: true,
      });
      assert.equal(access.error, undefined);
      assert.deepEqual(access.accessList, [
        { address: token.toLowerCase(), storageKeys: [row.slot] },
      ]);
    }
  }

  await stop(root, "validator");
  const configPath = join(root, "full", "network.json");
  const config = json(configPath);
  const toggleIndexes = async (History) => {
    await stop(root, "full");
    writeFileSync(configPath, JSON.stringify({ ...config, History }));
    await start(root, "full");
    const status = await api(root, "full", "/status");
    assert.equal(status.StateScheme, "path");
    return status;
  };
  await toggleIndexes({ Logs: 1, Transactions: 1 });
  await waitFor(async () => {
    const { Ranges } = await api(root, "full", "/status");
    return BigInt(Ranges.TransactionIndexFrom) > rows.at(-1).receipt.blockNumber;
  }, "old hash indexes expire");
  const savedLogs = { ...range, address: token, topics: [approval, ownerTopic] };
  assert.deepEqual(await logs(savedLogs), expectedLogs);
  for (const row of rows) {
    const { blockHash, transactionIndex } = row.receipt;
    assert.equal(await request("eth_getTransactionByHash", row.hash), null);
    assert.equal(await request("eth_getTransactionReceipt", row.hash), null);
    const all = await request("eth_getBlockReceipts", blockHash);
    assert.equal(BigInt(all[transactionIndex].daFee), row.daFee);
    assert.equal(all[transactionIndex].transactionHash, row.hash);
  }
  const disabled = await toggleIndexes({ DisableLogs: true, Transactions: 1 });
  assert.equal(disabled.Ranges.LogIndexFrom, null);
  assert.deepEqual(await logs(savedLogs), expectedLogs);
  await toggleIndexes({ Logs: 0, Transactions: 0 });
  // Check the fallback immediately, then compare once both indexes are back.
  assert.deepEqual(await logs(savedLogs), expectedLogs);
  await waitFor(async () => {
    const { Ranges } = await api(root, "full", "/status");
    return (
      Ranges.LogIndexFrom !== null &&
      BigInt(Ranges.LogIndexFrom) <= rows[0].receipt.blockNumber &&
      BigInt(Ranges.TransactionIndexFrom) <= rows[0].receipt.blockNumber
    );
  }, "log and transaction indexes rebuild from saved receipts and blocks");
  assert.deepEqual(await logs(savedLogs), expectedLogs);
  for (const row of rows) {
    const receipt = await request("eth_getTransactionReceipt", row.hash);
    assert.equal(BigInt(receipt.daFee), row.daFee);
  }
  if (values.archive) {
    const head = await api(root, "full", "/head");
    await exportHistory(root, "full", head.H, values.archive);
  }
  console.log(
    JSON.stringify({
      nonces: [initialNonce, initialNonce + 1],
      transactions: rows.map((r) => r.hash),
      daFeeWei: String(totalDA),
      networkFeeWei: String(totalFee),
    }),
  );
}

const failures = [];
try {
  await run();
} catch (error) {
  failures.push(error);
}
for (const result of await Promise.allSettled(participants.map((name) => stop(root, name)))) {
  if (result.status === "rejected") failures.push(result.reason);
}
if (failures.length)
  throw new AggregateError(failures, "Wallet devnet acceptance failed. Evidence: " + root);
rmSync(root, { recursive: true, force: true });
