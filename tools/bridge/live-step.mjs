import { parseAppendedMessage } from "@metisl2/sdk/wallet";
import { genericSlot as readySlot, bootstrap, single } from "./openings.mjs";
// Local ceremony for the signed Gloas bridge run. Both wallet CLIs produce ordinary calldata.
import { acceptedSlots } from "../da/accepted-layout.mjs";
import { deployer, bridgeOwner } from "./accounts.mjs";
import { assetStep } from "./asset-step.mjs";
import { cacheVector } from "./cache-vector.mjs";
import { compatibleUpgrade } from "./compatible-upgrade.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, renameSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  encodeFunctionData,
  http,
  keccak256,
  parseTransaction,
  recoverTransactionAddress,
  isAddressEqual,
  toHex,
} from "viem";
import { privateKeyToAccount } from "viem/accounts";
import { parseProtocolJSON } from "../da/protocol-json.mjs";
const [work, l2RPC, action] = process.argv.slice(2);
const load = (p) => parseProtocolJSON(readFileSync(p));
const file = (p) => join(work, p);
const save = (p, v) =>
  writeFileSync(
    file(p),
    JSON.stringify(v, (_, x) => (typeof x === "bigint" ? x.toString() : x)),
  );
const cfg = load(file("bridge.json")),
  route = load(file("route.json"));
const { el0: submissionRPC, el1: l1RPC } = load(file("sources.json"));
const m = load(file("source/manifest.json"));
const a = load("spec/protocol/v1.json").SystemAddresses;
const abi = (name) => load("contracts/out/" + name + ".sol/" + name + ".json").abi;
const chain = defineChain({
  id: m.GenericBridge.L1ChainID,
  name: "Bridge development",
  nativeCurrency: { name: "Ether", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [l1RPC] } },
});
const l1 = createPublicClient({ chain, transport: http(l1RPC) }),
  l2 = createPublicClient({ transport: http(l2RPC) });
const { config: owners } = load(file("bridge-deployment/plan.json"));
const read = (client, name, address, functionName, args = []) =>
  client.readContract({ abi: abi(name), address, functionName, args });
const calldata = (name, functionName, args) =>
  encodeFunctionData({ abi: abi(name), functionName, args });
const signers = new Map(),
  signed = [];
const worker = privateKeyToAccount(toHex(9, { size: 32 })).address;
const sign = async (id, to, data, value = 0n) => {
  const account = privateKeyToAccount(toHex(id, { size: 32 }));
  const nonce =
    signers.get(id) ??
    (await l2.getTransactionCount({ address: account.address, blockTag: "latest" }));
  signed.push(
    await account.signTransaction({
      chainId: m.ChainID,
      type: "eip1559",
      nonce,
      to,
      data,
      value,
      gas: 8000000n,
      maxFeePerGas: 2000000000n,
      maxPriorityFeePerGas: 1n,
    }),
  );
  signers.set(id, nonce + 1);
};
// Persistent bootstrap may be interrupted between Ethereum inclusion and saving the next L2 transaction.
let operation = 0;
const txL1 = async ({ to, data, value }, account = deployer) => {
  const wallet = createWalletClient({ chain, transport: http(submissionRPC), account });
  const request = { to, data, value: BigInt(value ?? 0) };
  let hash;
  if (process.env.METIS_BRIDGE_CEREMONY) {
    const path = file(process.env.METIS_BRIDGE_CEREMONY + "." + operation++ + ".tx");
    if (!existsSync(path)) {
      const raw = await wallet.signTransaction(await wallet.prepareTransactionRequest(request));
      writeFileSync(path + ".tmp", raw, { mode: 0o600 });
      renameSync(path + ".tmp", path);
    }
    const serializedTransaction = readFileSync(path, "utf8");
    const saved = parseTransaction(serializedTransaction);
    assert.equal(saved.chainId, chain.id, "ceremony chain changed");
    assert(
      isAddressEqual(
        await recoverTransactionAddress({ serializedTransaction }),
        wallet.account.address,
      ),
      "ceremony signer changed",
    );
    assert(isAddressEqual(saved.to, request.to), "ceremony destination changed");
    assert.equal(saved.data ?? "0x", request.data ?? "0x", "ceremony calldata changed");
    assert.equal(saved.value ?? 0n, request.value, "ceremony value changed");
    hash = keccak256(serializedTransaction);
    if (!(await l1.getTransaction({ hash }).catch(() => null))) {
      await wallet.sendRawTransaction({ serializedTransaction });
    }
  } else hash = await wallet.sendTransaction(request);
  const r = await l1.waitForTransactionReceipt({ hash, pollingInterval: 500 });
  assert.equal(r.transactionHash, hash);
  assert.equal(r.status, "success");
  return r;
};
const opening = (client, address, slots, blockHash) =>
  client.request({
    method: "eth_getProof",
    params: [address, slots, { blockHash, requireCanonical: true }],
  });

const parsed = (args, direction) =>
  parseAppendedMessage(
    { ...args, messageID: args.messageId },
    { domain: cfg.outboxInstances[direction].domain, direction },
  );

const cli = (script, ...args) =>
  JSON.parse(
    execFileSync("node", ["tools/bridge/" + script + ".mjs", file("wallet-route.json"), ...args], {
      encoding: "utf8",
    }),
  );
save("wallet-route.json", { ...cfg, l1RPC, l2RPC });
const origin = await read(l2, "L1Origin", a.L1Origin, "latest");
const originID = await read(l2, "L1Origin", a.L1Origin, "identity", [origin]);
const maxData = (name, fn, args) =>
  calldata(name, fn, args).padEnd(2 + 2 * m.GenericBridge.MaxDataBytes, "f");
const gas = String(m.GenericBridge.MaxTargetGas);
const historicalTargetGas = "100000";
// Exercise admission changes after a maximum-size message, before its first delivery.
const reduced = [120000n, 1024n];
async function checkLimits(client, name, address, [gasLimit, byteLimit]) {
  assert.equal(await read(client, name, address, "maxTargetGas"), gasLimit);
  assert.equal(await read(client, name, address, "maxDataBytes"), byteLimit);
  assert.equal(await read(client, name, address, "feeVersion"), 1n);
  const quote = (gas, bytes) => read(client, name, address, "quoteGeneric", [gas, bytes]);

  await quote(gasLimit, byteLimit);
  await assert.rejects(quote(gasLimit + 1n, 0n), /InvalidSend/);
  await assert.rejects(quote(1n, byteLimit + 1n), /InvalidSend/);
}
async function checkReduction(client, name, address) {
  await checkLimits(client, name, address, reduced);
  const logs = await client.getContractEvents({
    address,
    abi: abi(name),
    eventName: "GenericLimitsChanged",
    fromBlock: 0n,
    strict: true,
  });
  const changes = logs.map(({ args }) => [args.maxTargetGas, args.maxDataBytes]);
  assert.deepEqual(changes, name === "L1BridgeHub" ? [[160000n, 4096n], reduced] : [reduced]);
  return logs.at(-1).transactionHash;
}
const vaultRecipient = privateKeyToAccount(toHex(10, { size: 32 })).address;
async function assertCallerApprovals(client, name, token, caller) {
  assert.equal(await read(client, name, token, "allowance", [caller, m.LiquidRecipient]), 2n);
  const approvals = await client.getContractEvents({
    address: token,
    abi: abi(name),
    eventName: "Approval",
    args: { owner: caller, spender: m.LiquidRecipient },
    fromBlock: 0n,
    strict: true,
  });
  assert.deepEqual(
    approvals.map((log) => log.args.value),
    [1n, 2n],
  );
  assert.equal(
    await client.getCode({ address: caller, blockNumber: approvals[0].blockNumber - 1n }),
    undefined,
  );
  assert.ok(await client.getCode({ address: caller, blockNumber: approvals[0].blockNumber }));
}
// These fresh runs have no other operating revenue or external transfers.
async function auditOperations(messages, withdrawals) {
  const fixed = BigInt(m.GenericBridge.FixedFeeWei);
  const logs = (eventName) =>
    l2.getContractEvents({
      address: a.L2Outbox,
      abi: abi("L2Outbox"),
      eventName,
      fromBlock: 0n,
      strict: true,
    });
  const appends = await logs("MessageAppended");
  assert.equal(appends.length, messages);
  const byBlock = new Map();
  for (const log of appends) {
    const msg = parsed(log.args, "m2e");
    assert.equal(msg.feeAmount, fixed);
    assert.equal(msg.feeVersion, 1n);

    byBlock.set(log.blockHash, (byBlock.get(log.blockHash) ?? 0n) + fixed);
  }
  let total = 0n;
  let spent = 0n;
  const end = await l2.getBlockNumber();
  for (let height = 1n; height <= end; height++) {
    const { BlockHash, Flows } = await l2.request({
      method: "metis_getFeeVaults",
      params: [toHex(height)],
    });
    const flow = Flows.OperationsVault;
    assert.equal(BigInt(flow.Opening), total);
    assert.equal(BigInt(flow.BridgeFees), byBlock.get(BlockHash) ?? 0n);
    assert.equal(BigInt(flow.ExternalIn), 0n);
    spent += BigInt(flow.Withdrawals);
    total += BigInt(flow.DAFeeWei) + BigInt(flow.BridgeFees) - BigInt(flow.Withdrawals);
    assert.equal(BigInt(flow.Closing), total);
  }
  assert.equal(spent, BigInt(withdrawals) * fixed);
  assert.equal(await l2.getBalance({ address: a.L2OperationsVault }), total);
}
if (action === "asset-release" || action === "asset-audit")
  await auditOperations(process.env.METIS_BRIDGE_ASSET === "asset" ? 3 : 2, 0);
if (action.startsWith("asset-")) {
  const asset = process.env.METIS_BRIDGE_ASSET;
  if (action === "asset-prepare-l1" && ["eth", "metis", "asset"].includes(asset)) {
    execFileSync("node", ["tools/bridge/native-backing.mjs", work, l2RPC, asset], {
      stdio: ["ignore", "ignore", "inherit"],
    });
  }
  if (action === "asset-release")
    execFileSync("bash", ["tools/bridge/static-delivery.sh", work, l2RPC, "asset-return"], {
      stdio: ["ignore", "ignore", "inherit"],
    });
  await assetStep({
    action,
    worker,
    cfg,
    m,
    a,
    route,
    abi,
    l1,
    l2,
    owners,
    file,
    load,
    save,
    sign,
    signed,
    txL1,
    opening,
    calldata,
    read,
    origin,
    originID,
    readySlot,
    parsed,
    cli,
  });
} else if (action === "activate" || action === "activate-routes") {
  // A mixed deployment already proved bootstrap while enabling assets.
  const [, stage] = await read(l2, "L2Outbox", a.L2Outbox, "bootstrap");
  const genericBootstrap = stage === 0 || action === "activate";
  if (genericBootstrap)
    execFileSync("node", ["tools/bridge/native-backing.mjs", work, l2RPC, "generic"], {
      stdio: ["ignore", "ignore", "inherit"],
    });
  const { acceptedID, height } = load(
    file(genericBootstrap ? "first.accepted.json" : "asset-bootstrap.accepted.json"),
  );
  const [record, id] = await read(l1, "L1Settlement", cfg.settlement, "readAcceptedRecord", [
    BigInt(height),
  ]);
  assert.equal(id, acceptedID);
  const { config, record: slots } = acceptedSlots(height);
  const domain = await read(l2, "L2Outbox", a.L2Outbox, "sourceDomain");
  const ready = readySlot(domain);
  const [p, d] = await Promise.all([
    opening(l1, route.address, [...config, ...slots], origin.blockHash),
    opening(l1, cfg.l1Dispatcher, [ready], origin.blockHash),
  ]);
  if (stage === 0)
    await sign(
      3,
      a.L2Outbox,
      calldata("L2Outbox", "proveBootstrap", [originID, id, record, bootstrap(p, height)]),
    );
  await sign(
    3,
    a.L2BridgeDispatcher,
    calldata("L2BridgeDispatcher", "prepareGenericReceiving", []),
  );
  await sign(
    3,
    a.L2Outbox,
    calldata("L2Outbox", "enableGenericSending", [originID, single(d, ready, 1n)]),
  );

  if (action === "activate") {
    assert.equal(m.GenericBridge.MaxTargetGas, 160_000);
    for (const [client, name, address] of [
      [l1, "L1BridgeHub", cfg.l1Hub],
      [l2, "L2Outbox", a.L2Outbox],
    ]) {
      await checkLimits(client, name, address, [160000n, 4096n]);
    }
    const targetData = maxData("DevelopmentERC20", "approve", [m.LiquidRecipient, 1n]);
    // All three activations precede this send in the same NORMAL candidate.
    const [quoted, version, price] = await read(l2, "L2Outbox", a.L2Outbox, "quoteGeneric", [
      BigInt(gas),
      BigInt((targetData.length - 2) / 2),
    ]);
    assert.equal(quoted, domain);
    await sign(
      3,
      a.L2Outbox,
      calldata("L2Outbox", "sendGeneric", [cfg.l1Token, targetData, BigInt(gas), domain, version]),
      price,
    );
    await sign(3, a.L2Outbox, calldata("L2Outbox", "setGenericLimits", reduced));
    await sign(3, worker, "0x", 80000000000000000n);
  }
} else if (action === "deliver-l1") {
  const l2Update = await checkReduction(l2, "L2Outbox", a.L2Outbox);
  await checkLimits(l1, "L1BridgeHub", cfg.l1Hub, [160000n, 4096n]);
  const { acceptedID, height } = load(file("enabled.accepted.json"));
  const b = m.GenericBridge;
  const registration = load(file("static-alternate-registration.json"));
  const alternate = load(file("alternate.accepted.json"));
  const registered = () =>
    read(l1, "HistoryRegistry", route.registry, "checkpointVersions", [registration.id]);
  assert.equal(await registered(), registration.registration.HistoryVersion);
  await compatibleUpgrade(
    work,
    l1,
    submissionRPC,
    "HistoryRegistry",
    b.HistoryRegistry,
    registered,
  );
  const accepted = () =>
    read(l1, "L1Settlement", cfg.settlement, "readAcceptedRecord", [BigInt(alternate.height)]);
  assert.equal((await accepted())[1], alternate.acceptedID);
  await compatibleUpgrade(work, l1, submissionRPC, "Settlement", b.Settlement, accepted);
  const prepared = () =>
    read(l1, "L1BridgeDispatcher", cfg.l1Dispatcher, "genericPrepared", [
      cfg.outboxInstances.m2e.domain,
    ]);
  assert.equal(await prepared(), true);
  await compatibleUpgrade(work, l1, submissionRPC, "Dispatcher", b.Receiver, prepared);
  execFileSync("bash", ["tools/bridge/static-delivery.sh", work, l2RPC], {
    stdio: ["ignore", "ignore", "inherit"],
  });
  const result = load(file("static-wallet-result.json"));
  const msg = (
    await l2.getContractEvents({
      address: a.L2Outbox,
      abi: abi("L2Outbox"),
      eventName: "MessageAppended",
      fromBlock: 0n,
    })
  )[0];
  const done = await l1.getTransactionReceipt({ hash: result.execution });
  assert.equal(done.status, "success");
  const sent = parsed(msg.args, "m2e");
  assert.deepEqual(
    await read(l1, "L1BridgeDispatcher", cfg.l1Dispatcher, "result", [sent.messageID]),
    [1, 0n],
  );
  const caller = await read(l1, "GenericCallerFactory", cfg.l1Factory, "callerAddress", [
    sent.sourceDomain,
    sent.sourceSender,
  ]);

  assert.equal(
    await read(l1, "DevelopmentERC20", cfg.l1Token, "allowance", [caller, m.LiquidRecipient]),
    1n,
  );
  const [record] = await read(l1, "L1Settlement", cfg.settlement, "readAcceptedRecord", [
    BigInt(height),
  ]);
  assert.equal(record.postAnchor.outbox.count, 1n);
  const domain = await read(l1, "L1BridgeHub", cfg.l1Hub, "sourceDomain");
  const ready = readySlot(domain);
  const p = await opening(l2, a.L2BridgeDispatcher, [ready], record.postAnchor.executionBlockHash);
  await txL1(
    {
      to: cfg.l1Hub,
      data: calldata("L1BridgeHub", "enableGenericSending", [
        BigInt(height),
        acceptedID,
        single(p, ready, 1n),
      ]),
    },
    bridgeOwner(owners.outboxOwner),
  );
  // A waiting EOA does not block a later ready message.
  const beforeVault = await l1.getBalance({ address: cfg.l1Vault });

  assert.equal(await l2.getCode({ address: worker }), undefined);
  const waiting = cli("prepare-send", "e2m", worker, "0x", gas);
  await txL1(waiting);
  const send = cli(
    "prepare-send",
    "e2m",
    a.L2ETH,
    maxData("L2BridgeETH", "approve", [m.LiquidRecipient, 1n]),
    gas,
  );
  await txL1(send);
  const probe = cli("prepare-send", "e2m", a.L1Origin, calldata("L1Origin", "latest", []), gas);
  await txL1(probe);

  const nextEpoch = cli(
    "prepare-send",
    "e2m",
    a.L2ETH,
    calldata("L2BridgeETH", "approve", [m.LiquidRecipient, 2n]),
    historicalTargetGas,
  );
  const receipt = await txL1(nextEpoch);
  assert.equal(
    (await l1.getBalance({ address: cfg.l1Vault })) - beforeVault,
    BigInt(send.value) + BigInt(waiting.value) + BigInt(probe.value) + BigInt(nextEpoch.value),
  );
  await txL1(
    { to: cfg.l1Hub, data: calldata("L1BridgeHub", "setGenericLimits", reduced) },
    bridgeOwner(owners.outboxOwner),
  );
  const l1Update = await checkReduction(l1, "L1BridgeHub", cfg.l1Hub);
  save("generic-limits.json", { l1Update, l2Update, reduced });
  const upgraded = await compatibleUpgrade(work, l1, submissionRPC, "Hub", b.Hub, () =>
    Promise.all([
      read(l1, "L1BridgeHub", cfg.l1Hub, "checkpoint"),
      read(l1, "L1BridgeHub", cfg.l1Hub, "maxTargetGas"),
      read(l1, "L1BridgeHub", cfg.l1Hub, "maxDataBytes"),
      read(l1, "L1BridgeHub", cfg.l1Hub, "feeVersion"),
      read(l1, "L1BridgeHub", cfg.l1Hub, "assetFee"),
      read(l1, "L1BridgeHub", cfg.l1Hub, "sealedRoot", [0n]),
    ]),
  );
  save("l1-send.json", {
    waiting: true,
    block: upgraded.blockHash,
    sentAt: receipt.blockHash,
    batch: true,
    multi: true,
    fee: BigInt(send.value) + BigInt(probe.value) + BigInt(nextEpoch.value),
    transaction: receipt.transactionHash,
    m2eExecution: done.transactionHash,
    m2eMessage: sent.messageID,
  });
} else if (action === "vault") {
  await auditOperations(1, 0);
  assert.equal(await l2.getBalance({ address: vaultRecipient }), 0n);
  await sign(3, m.OperationsVaultOwner, "0x", 80000000000000000n);
  await sign(
    6,
    a.L2OperationsVault,
    calldata("L2OperationsVault", "withdraw", [
      vaultRecipient,
      BigInt(m.GenericBridge.FixedFeeWei),
    ]),
  );
} else if (action === "extend-outbox") {
  const data = calldata("DevelopmentERC20", "approve", [m.LiquidRecipient, 2n]);
  const tx = cli("prepare-send", "m2e", cfg.l1Token, data, historicalTargetGas);
  await sign(3, tx.to, tx.data, BigInt(tx.value));
} else if (action === "static-history-audit") {
  execFileSync("bash", ["tools/bridge/static-delivery.sh", work, l2RPC, "static-history"], {
    stdio: ["ignore", "ignore", "inherit"],
  });
  const messages = await l2.getContractEvents({
    address: a.L2Outbox,
    abi: abi("L2Outbox"),
    eventName: "MessageAppended",
    fromBlock: 0n,
    strict: true,
  });
  const [first, update] = messages.map((log) => parsed(log.args, "m2e"));

  assert.equal(first.generic.targetGas, BigInt(gas));
  assert.equal((first.generic.data.length - 2) / 2, 4096);
  assert.equal(update.generic.targetGas, BigInt(historicalTargetGas));
  assert.equal(first.sourceSender, update.sourceSender);
  const caller = await read(l1, "GenericCallerFactory", cfg.l1Factory, "callerAddress", [
    first.sourceDomain,
    first.sourceSender,
  ]);
  await assertCallerApprovals(l1, "DevelopmentERC20", cfg.l1Token, caller);
  await auditOperations(2, 1);
} else if (action === "audit") {
  const { fee, block, waiting, batch, multi } = load(file("l1-send.json"));

  await auditOperations(1, 1);
  assert.equal(
    await l2.getBalance({ address: vaultRecipient }),
    BigInt(m.GenericBridge.FixedFeeWei),
  );
  const logs = await l1.getContractEvents({
    address: cfg.l1Hub,
    abi: abi("L1BridgeHub"),
    eventName: "MessageAppended",
    fromBlock: BigInt(cfg.l1HubFromBlock),
  });
  assert.equal(logs.length, multi ? 4 : batch ? 3 : waiting ? 2 : 1);
  const sent = logs.map((log) => parsed(log.args, "e2m"));
  for (const [i, msg] of sent.entries()) {
    const result = await read(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "result", [
      msg.messageID,
    ]);
    assert.deepEqual(result, [waiting && i === 0 ? 0 : 1, 0n]);
  }
  assert.equal(
    await l1.getBalance({ address: cfg.l1Vault }),
    sent.reduce((n, m) => n + m.feeAmount, 0n),
  );
  const first = sent[waiting ? 1 : 0],
    delivered = first;

  assert.equal(first.generic.targetGas, BigInt(gas));
  assert.equal((first.generic.data.length - 2) / 2, 4096);
  if (multi)
    assert.equal(
      sent[3].generic.targetGas,

      BigInt(historicalTargetGas),
    );
  const caller = await read(l2, "GenericCallerFactory", a.L2CallerFactory, "callerAddress", [
    delivered.sourceDomain,
    first.sourceSender,
  ]);
  await assertCallerApprovals(l2, "L2BridgeETH", a.L2ETH, caller);
  const cached = cli("prepare-execution", "e2m", String(delivered.sourceNonce), "cached", block);
  await l2.call({ account: worker, to: cached.to, data: cached.data });
  save("cache-vector.json", {
    ...(await cacheVector(l2, a, m, cfg, route, abi, cached.data, load(file("upgrade-Hub.json")))),
    fee: Number(first.feeAmount),
    messageID: delivered.messageID,
  });
  save("bridge-result.json", {
    fee,
    sourceNonce: String(delivered.sourceNonce),
    e2mMessage: delivered.messageID,
    originID,
    targetGas: gas,
    dataBytes: m.GenericBridge.MaxDataBytes,
  });
} else throw Error("unknown bridge stage " + action);
console.log(JSON.stringify(signed));
