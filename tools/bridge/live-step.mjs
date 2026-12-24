import { parseWalletMessage } from "@metisl2/sdk/wallet";
import { prepareFeeClaim } from "@metisl2/sdk/claim";
// Local ceremony for the signed Gloas bridge run. Both wallet CLIs produce ordinary calldata.
import { acceptedSlots } from "../da/accepted-layout.mjs";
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
  encodeAbiParameters,
  http,
  keccak256,
  parseAbiParameters,
  parseTransaction,
  recoverTransactionAddress,
  isAddressEqual,
  stringToHex,
  toHex,
} from "viem";
import { privateKeyToAccount, mnemonicToAccount } from "viem/accounts";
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
const wallet = createWalletClient({
  chain,
  transport: http(submissionRPC),
  account: mnemonicToAccount("test test test test test test test test test test test junk"),
});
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
const txL1 = async ({ to, data, value }) => {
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

const readySlot = (domain) =>
  keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,bytes32"), [
      keccak256(stringToHex("METIS_GENERIC_RECEIVE_PREPARED_V1")),
      domain,
    ]),
  );
const entry = (p, key) => {
  const x = p.storageProof.find((r) => BigInt(r.key) === BigInt(key));
  assert(x);
  return x;
};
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
  const quote = (gas, bytes) =>
    read(client, name, address, "quoteGenericFee", [
      m.LiquidRecipient,
      "0x" + "ff".repeat(Number(bytes)),
      gas,
    ]);
  await quote(gasLimit, byteLimit);
  await assert.rejects(quote(gasLimit + 1n, 0n), /InvalidSend/);
  await assert.rejects(quote(0n, byteLimit + 1n), /InvalidSend/);
}
async function checkReduction(client, name, address) {
  await checkLimits(client, name, address, reduced);
  const logs = await client.getContractEvents({
    address,
    abi: abi(name),
    eventName: "GenericLimitsUpdated",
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
  const fees = await logs("BridgeFeeCollected");
  assert.equal(appends.length, messages);
  assert.equal(fees.length, messages);
  const byBlock = new Map();
  for (const [index, log] of appends.entries()) {
    const msg = parseWalletMessage(log.args.envelope, {
      direction: "m2e",
      domain: cfg.outboxInstances.m2e.domain,
    });
    const fee = fees[index];
    assert.equal(fee.transactionHash, log.transactionHash);
    assert.equal(fee.args.messageId, log.args.messageID);
    assert.equal(msg.messageID, fee.args.messageId);
    assert.equal(msg.fee.amountWei, fixed);
    assert.equal(fee.args.amountWei, fixed);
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
  if (action === "asset-prepare-l1" && (asset === "eth" || asset === "metis")) {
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
    wallet,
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
    entry,
    cli,
  });
} else if (action === "activate" || action === "activate-routes") {
  const { acceptedID, height } = load(
    file(action === "activate" ? "first.accepted.json" : "asset-bootstrap.accepted.json"),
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
  assert.equal(BigInt(entry(d, ready).value), 1n);
  const proof = {
    account: p.accountProof,
    config: config.map((k) => entry(p, k).proof),
    record: slots.map((k) => entry(p, k).proof),
  };
  const boot = [originID, acceptedID, record, proof];
  await sign(
    3,
    a.L2BridgeDispatcher,
    calldata("L2BridgeDispatcher", "enableReceiving", [cfg.outboxInstances.e2m.domain, ...boot]),
  );
  await sign(
    3,
    a.L2Outbox,
    calldata("L2Outbox", "enableSending", [
      domain,
      ...boot,
      { account: d.accountProof, prepared: entry(d, ready).proof },
    ]),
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
    const send = cli("prepare-send", "m2e", cfg.l1Token, targetData, gas);
    await sign(3, send.to, send.data, BigInt(send.value));
    await sign(3, a.L2Outbox, calldata("L2Outbox", "setGenericLimits", reduced));
    for (const address of [worker, m.FeeLedgerOwner])
      await sign(3, address, "0x", 80000000000000000n);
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
    read(l1, "L1BridgeDispatcher", cfg.l1Dispatcher, "receivePrepared", [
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
  assert.equal(
    await read(l1, "L1BridgeDispatcher", cfg.l1Dispatcher, "messageStatus", [msg.args.messageID]),
    1,
  );
  const caller = await read(l1, "GenericCallerFactory", cfg.l1Factory, "callerAddress", [
    msg.args.sourceDomain,
    parseWalletMessage(msg.args.envelope, {
      direction: "m2e",
      domain: cfg.outboxInstances.m2e.domain,
    }).sourceSender,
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
  await txL1({
    to: cfg.l1Hub,
    data: calldata("L1BridgeHub", "enableSending", [
      domain,
      BigInt(height),
      acceptedID,
      p.accountProof,
      entry(p, ready).proof,
    ]),
  });
  // An EOA remains a legal waiting Generic target. Its earlier nonce must
  // not block execution or earn a fee from the later, ready message.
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
  // A real Generic target revert consumes the adjacent message permanently.
  const failed = cli("prepare-send", "e2m", a.L1Origin, "0xffffffff", gas);
  await txL1(failed);
  const nextEpoch = cli(
    "prepare-send",
    "e2m",
    a.L2ETH,
    calldata("L2BridgeETH", "approve", [m.LiquidRecipient, 2n]),
    historicalTargetGas,
  );
  const receipt = await txL1(nextEpoch);
  assert.equal(
    await read(l1, "L1BridgeEscrow", cfg.l1Escrow, "totalLockedFeeWei"),
    BigInt(send.value) + BigInt(waiting.value) + BigInt(failed.value) + BigInt(nextEpoch.value),
  );
  await txL1({ to: cfg.l1Hub, data: calldata("L1BridgeHub", "setGenericLimits", reduced) });
  const l1Update = await checkReduction(l1, "L1BridgeHub", cfg.l1Hub);
  save("generic-limits.json", { l1Update, l2Update, reduced });
  const upgraded = await compatibleUpgrade(work, l1, submissionRPC, "Hub", b.Hub, () =>
    Promise.all([
      read(l1, "L1BridgeHub", cfg.l1Hub, "checkpoint"),
      read(l1, "L1BridgeHub", cfg.l1Hub, "maxTargetGas"),
      read(l1, "L1BridgeHub", cfg.l1Hub, "maxDataBytes"),
      read(l1, "L1BridgeHub", cfg.l1Hub, "feeVersion"),
      read(l1, "L1BridgeHub", cfg.l1Hub, "assetServiceGasUnits"),
      read(l1, "L1BridgeHub", cfg.l1Hub, "sealedRoot", [domain, 0n]),
    ]),
  );
  save("l1-send.json", {
    waiting: true,
    block: upgraded.blockHash,
    sentAt: receipt.blockHash,
    batch: true,
    multi: true,
    fee: BigInt(send.value) + BigInt(failed.value) + BigInt(nextEpoch.value),
    transaction: receipt.transactionHash,
    m2eExecution: done.transactionHash,
    m2eMessage: msg.args.messageID,
  });
} else if (action === "claim") {
  const { fee } = load(file("l1-send.json"));
  assert.equal(await read(l2, "L2FeeLedger", a.L2FeeLedger, "claimableETHWei", []), BigInt(fee));
  const claim = await prepareFeeClaim(
    l2,
    (await l2.getBlock()).hash,
    a.L2FeeLedger,
    m.FeeLedgerOwner,
  );
  assert.equal(claim.from.toLowerCase(), m.FeeLedgerOwner.toLowerCase());
  await sign(8, claim.to, claim.data);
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
  const [first, update] = messages.map((msg) =>
    parseWalletMessage(msg.args.envelope, {
      direction: "m2e",
      domain: cfg.outboxInstances.m2e.domain,
    }),
  );
  assert.equal(first.generic.targetGasLimit, BigInt(gas));
  assert.equal((first.generic.data.length - 2) / 2, 4096);
  assert.equal(update.generic.targetGasLimit, BigInt(historicalTargetGas));
  assert.equal(first.sourceSender, update.sourceSender);
  const caller = await read(l1, "GenericCallerFactory", cfg.l1Factory, "callerAddress", [
    first.sourceDomain,
    first.sourceSender,
  ]);
  await assertCallerApprovals(l1, "DevelopmentERC20", cfg.l1Token, caller);
  await auditOperations(2, 1);
} else if (action === "audit") {
  const { fee, block, waiting, batch, multi } = load(file("l1-send.json"));
  assert.equal(
    await read(l2, "L2BridgeETH", a.L2ETH, "balanceOf", [m.FeeLedgerOwner]),
    BigInt(fee),
  );
  assert.equal(await read(l2, "L2FeeLedger", a.L2FeeLedger, "totalClaimedETHWei"), BigInt(fee));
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
  if (waiting) {
    assert.equal(
      await read(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "messageStatus", [
        logs[0].args.messageID,
      ]),
      0,
    );
  }
  if (batch) {
    assert.equal(
      await read(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "messageStatus", [
        logs[2].args.messageID,
      ]),
      2,
    );
  }
  if (multi)
    assert.equal(
      await read(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "messageStatus", [
        logs[3].args.messageID,
      ]),
      1,
    );
  const delivered = logs[waiting ? 1 : 0].args;
  assert.equal(
    await read(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "messageStatus", [
      delivered.messageID,
    ]),
    1,
  );
  const first = parseWalletMessage(delivered.envelope, {
    direction: "e2m",
    domain: cfg.outboxInstances.e2m.domain,
  });
  assert.equal(first.generic.targetGasLimit, BigInt(gas));
  assert.equal((first.generic.data.length - 2) / 2, 4096);
  if (multi)
    assert.equal(
      parseWalletMessage(logs[3].args.envelope, {
        direction: "e2m",
        domain: cfg.outboxInstances.e2m.domain,
      }).generic.targetGasLimit,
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
    fee: Number(first.fee.amountWei),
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
