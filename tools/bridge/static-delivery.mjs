// Fresh-chain wallet acceptance. No Executor key or Metis RPC enters the wallet process.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { withObjectFault } from "./static-outage.mjs";
import { bridgeMessageID } from "@metisl2/sdk/bridge";
const exec = promisify(execFile);
import { readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  http,
  decodeAbiParameters,
  decodeFunctionData,
  encodeFunctionData,
  parseEther,
  parseEventLogs,
  keccak256,
  toHex,
} from "viem";
import { generatePrivateKey, privateKeyToAccount, mnemonicToAccount } from "viem/accounts";
import {
  bridgeTreeID,
  discoverStaticBatch,
  discoverStaticExecution,
  rootProofCodec,
  staticExecution,
} from "@metisl2/sdk/static-execution";
import { parseProtocolJSON, stringifyProtocolJSON } from "../da/protocol-json.mjs";
const [work, origin, range] = process.argv.slice(2);
const file = (p) => join(work, p),
  load = (p) => parseProtocolJSON(readFileSync(file(p))),
  save = (p, v) => writeFileSync(file(p), stringifyProtocolJSON(v));
const suite = load("bridge.json"),
  route = load("route.json"),
  genesis = load("source/manifest.json");
const sources = load("sources.json"),
  { acceptedID } = load(range + ".accepted.json");
const m = genesis.GenericBridge,
  instance = suite.outboxInstances.m2e;
const tree = bridgeTreeID({
  sourceDomain: instance.domain,
  outboxInstanceId: instance.id,
  bridgeVersion: instance.bridgeVersion,
  epochCapacity: BigInt(m.EpochCapacity),
});
const config = {
  rpc: sources.el1,
  chainId: m.L1ChainID,
  genesisHash: route.genesisHash,
  dispatcher: suite.l1Dispatcher,
  receiver: m.Receiver,
  settlementDeployment: m.Settlement,
  registry: route.registry,
  settlement: route.address,
  network: route.network,
  instance: route.instance,
};
save("static-wallet.json", config);
const chain = defineChain({
  id: config.chainId,
  name: "Bridge development",
  nativeCurrency: { name: "Ether", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [config.rpc] } },
});
const treasury = mnemonicToAccount("test test test test test test test test test test test junk");
const wallet = createWalletClient({
  chain,
  transport: http(sources.el0),
  account: privateKeyToAccount(generatePrivateKey()),
});
const l1 = createPublicClient({ chain, transport: http(config.rpc) });
const plan = async (base, nonce = 0, width = 1) =>
  JSON.parse(
    (
      await exec(
        "node",
        [
          "tools/bridge/static-wallet.mjs",
          file("static-wallet.json"),
          base,
          tree,
          String(BigInt(nonce) / BigInt(m.EpochCapacity)),
          String(nonce),
          String(width),
        ],
        { maxBuffer: 8 << 20 },
      )
    ).stdout,
  );
const { abi } = JSON.parse(
  readFileSync("contracts/out/L1BridgeDispatcher.sol/L1BridgeDispatcher.json"),
);
function firstProof(receipt, expectedRoot) {
  const events = parseEventLogs({
    abi,
    eventName: "FirstRootProof",
    logs: receipt.logs.filter(
      (log) => log.address.toLowerCase() === suite.l1Dispatcher.toLowerCase(),
    ),
    strict: true,
  });
  assert.equal(events.length, 1);
  const { identity, digest, proof } = events[0].args;
  assert.equal(identity, expectedRoot);
  assert.equal(keccak256(proof), digest);
  return events[0].args;
}
async function compareGo(base, ref, tx, nonce = 0, width = 1) {
  const source = {
    sourceChainId: genesis.ChainID,
    sourceNetworkInstanceId: genesis.Instance,
    targetChainId: m.L1ChainID,
    targetNetworkInstanceId: route.genesisHash,
    outboxInstanceId: instance.id,
    bridgeVersion: instance.bridgeVersion,
    direction: 1,
  };
  const path = "static-source-" + instance.id + ".json";
  save(path, source);
  const go = JSON.parse(
    (
      await exec(
        "go",
        [
          "run",
          "./cmd/metis-executor",
          "proof",
          "open",
          "--origin",
          base,
          "--route",
          file("route.json"),
          "--network",
          file("source"),
          "--source-domain",
          file(path),
          "--ref",
          ref,
          "--nonce",
          String(nonce),
          "--width",
          String(width),
        ],
        { maxBuffer: 8 << 20 },
      )
    ).stdout,
  );
  const {
    args: [identity, , raw, aux],
  } = decodeFunctionData({ abi, data: tx.data });
  assert.equal(identity.sourceDomain, instance.domain);
  const canonicals = width === 1 ? [raw] : raw;
  assert.equal(go.Transaction.To.toLowerCase(), tx.to.toLowerCase());
  assert.equal(go.Transaction.Data, tx.data);
  assert.deepEqual(go.Envelopes, canonicals);
  assert.deepEqual(go.Aux, aux);
  assert.deepEqual(go.MessageIDs, canonicals.map(bridgeMessageID));
  return go.MessageIDs[0];
}
const terms = { gas: 5_000_000, maxFeePerGas: 10_000_000_000, maxPriorityFeePerGas: 1_000_000_000 };
async function checkPublicPlan(base, tx, refs, ids, protectedData) {
  const input = "delivery-plan-" + range + ".json";
  save(input, {
    origin: base,
    chainID: chain.id,
    ...terms,
    payer: wallet.account.address,
    to: tx.to,
    data: tx.data,
    protected: protectedData,
    start: 0,
    count: ids.length,
    refs,
    ids,
  });
  const { stdout } = await exec(
    "go",
    ["test", "-count=1", "-v", "./sdk/bridgeclient", "-run", "^TestPublicDeliveryPlan$"],
    { env: { ...process.env, METIS_PLAN_INPUT: resolve(file(input)) } },
  );
  writeFileSync(file("delivery-plan-" + range + ".log"), stdout);
  for (const suffix of ["", "/replaced", "/reorg"]) {
    assert(stdout.includes("--- PASS: TestPublicDeliveryPlan" + suffix + " ("), stdout);
  }
  if (range === "enabled") assert.match(stdout, /protected=true static requests=/);
}
const send = async (tx) => {
  assert.equal(tx.value, "0x0");
  const hash = await wallet.sendTransaction({ ...tx, value: BigInt(tx.value) });
  const r = await l1.waitForTransactionReceipt({ hash, pollingInterval: 500 });
  assert.equal(r.status, "success");
  return r;
};
async function fundWallet() {
  const funder = createWalletClient({ chain, account: treasury, transport: http(sources.el0) });
  const funding = await funder.sendTransaction({
    to: wallet.account.address,
    value: parseEther("0.1"),
  });
  assert.equal(
    (await l1.waitForTransactionReceipt({ hash: funding, pollingInterval: 500 })).status,
    "success",
  );
  return funding;
}
if (range === "asset-return") {
  for (const epoch of process.env.METIS_BRIDGE_ASSET === "asset" ? [0, 1] : [0]) {
    const nonce = epoch * m.EpochCapacity;
    const delivery = await plan(origin, nonce);
    assert.equal(delivery.rootRef, load("static-" + epoch + ".json").rootRef);
    assert.equal(delivery.transactions.length, 1);
    const [tx] = delivery.transactions;
    assert.equal(tx.to.toLowerCase(), suite.l1Dispatcher.toLowerCase());
    await compareGo(origin, delivery.rootRef, tx, nonce);
    save("static-execute-" + epoch + ".json", tx);
  }
  if (process.env.METIS_BRIDGE_ASSET === "asset") {
    // The complete interval exercises automatic splitting. Leave nonce 1
    // pending on chain for the mapping retirement and refund checks.
    await fundWallet();
    const multi = await discoverStaticBatch(new URL(origin), l1, config, [
      { tree, epoch: 0n, nonce: 0n, width: 2n },
      { tree, epoch: 1n, nonce: 2n, width: 1n },
    ]);
    const [tx] = multi.transactions;
    const {
      args: [{ roots, ranges }],
    } = decodeFunctionData({ abi, data: tx.data });
    assert.equal(roots.length, 2);
    assert.deepEqual(
      ranges.map((r) => r.startNonce),
      [0n, 2n],
    );
    const ids = ranges.flatMap((r) => r.envelopes.map(bridgeMessageID));
    assert.equal(new Set(ids).size, 3);
    await checkPublicPlan(origin, tx, multi.rootRefs, ids);
  }
  process.exit(0);
}
const preferred = load("static-manifest.json");
const missing = (m) => `v1/root-evidence/${m.rootIdentity}/${m.evidence}.bin`;
if (range === "static-history") {
  const latest = load("static-history-manifest.json");
  assert.equal(latest.count, "2");
  assert.equal(preferred.count, "1");
  assert.notEqual(latest.rootIdentity, preferred.rootIdentity);
  const fallback = await withObjectFault(origin, missing(latest), (base) => plan(base));
  assert.equal(fallback.rootRef, preferred.rootRef);
  const [tx] = fallback.transactions;
  const messageID = await compareGo(origin, fallback.rootRef, tx);
  for (const [object, reason] of [
    [`v1/rootrefs/${latest.rootRef}.bin`, /RootRef identity mismatch/],
    [`v1/accepted/${acceptedID}/record.bin`, /AcceptedRecord identity mismatch/],
  ]) {
    await withObjectFault(
      origin,
      object,
      (base) =>
        assert.rejects(
          () =>
            staticExecution(
              new URL(base),
              l1,
              config,
              { tree, epoch: 0n, nonce: 1n },
              latest.rootRef,
            ),
          reason,
        ),
      true,
    );
  }
  const second = await plan(origin, 1);
  assert.equal(second.rootRef, latest.rootRef);
  const secondMessage = await compareGo(origin, second.rootRef, second.transactions.at(-1), 1);
  assert.notEqual(secondMessage, messageID);
  const funding = await fundWallet();
  const replay = await send(tx);
  const batch = await plan(origin, 0, 2);
  assert.equal(batch.rootRef, latest.rootRef);
  const rangeTx = batch.transactions.at(-1);
  await compareGo(origin, batch.rootRef, rangeTx, 0, 2);
  save(
    "static-wallet-ranges.json",
    [preferred, latest].map((m, nonce) => ({
      tree,
      epoch: "0",
      nonce: String(nonce),
      rootRef: m.rootRef,
    })),
  );
  const { stdout } = await exec(process.execPath, [
    "tools/bridge/static-wallet.mjs",
    file("static-wallet.json"),
    origin,
    "--ranges",
    file("static-wallet-ranges.json"),
  ]);
  const multi = JSON.parse(stdout);
  assert.deepEqual(multi.rootRefs, [preferred.rootRef, latest.rootRef]);
  const calls = [tx, second.transactions.at(-1)].map((t) =>
    decodeFunctionData({ abi, data: t.data }),
  );
  const decoded = decodeFunctionData({ abi, data: multi.transactions.at(-1).data });
  assert.equal(decoded.functionName, "executeMessages");
  const [{ roots, ranges }] = decoded.args;
  assert.equal(roots.length, 2);
  assert.equal(ranges.length, 2);
  for (const [i, part] of ranges.entries()) {
    const [identity, , raw, auxiliary] = calls[i].args;
    assert.equal(part.startNonce, BigInt(i));
    assert.deepEqual(roots[part.rootIndex].identity, identity);
    assert.deepEqual(part.envelopes, [raw]);
    assert.deepEqual(part.auxiliaryHashes, auxiliary);
  }
  for (const dependency of multi.transactions.slice(0, -1)) await send(dependency);
  const delivered = await send(multi.transactions.at(-1));
  assert.equal(roots[ranges[0].rootIndex].authenticationEvidence, "0x");
  const { proof } = firstProof(delivered, latest.rootIdentity);
  assert.equal(proof, roots[ranges[1].rootIndex].authenticationEvidence);
  const rangeReplay = await send(rangeTx);
  assert.equal(replay.logs.length, 0);
  assert.equal(rangeReplay.logs.length, 0);
  assert.equal(
    await l1.readContract({
      address: suite.l1Dispatcher,
      abi,
      functionName: "messageStatus",
      args: [secondMessage],
    }),
    1,
  );
  assert.equal(
    await l1.readContract({
      address: suite.l1Dispatcher,
      abi,
      functionName: "messageStatus",
      args: [messageID],
    }),
    1,
  );
  save("static-history-result.json", {
    account: wallet.account.address,
    funding,
    cachedReplay: replay.transactionHash,
    secondExecution: delivered.transactionHash,
    multiRootExecution: delivered.transactionHash,
    multiRootRefs: multi.rootRefs,
    rangeReplay: rangeReplay.transactionHash,
    gasUsed: {
      cachedReplay: replay.gasUsed,
      multiRootExecution: delivered.gasUsed,
      rangeReplay: rangeReplay.gasUsed,
    },
    unavailable: latest.rootRef,
    selected: fallback.rootRef,
    messageID,
    secondMessage,
  });
  process.exit(0);
}
const alt = load("static-alternate.json");
assert.equal(preferred.rootIdentity, alt.rootIdentity);
assert.notEqual(preferred.evidence, alt.evidence);
const [already] = await l1.readContract({
  address: suite.l1Dispatcher,
  abi,
  functionName: "authenticatedRoots",
  args: [alt.rootIdentity],
});
assert.equal(already, false, "the pre-upgrade root must first authenticate after the upgrade");
const first = await withObjectFault(origin, missing(preferred), (base) => plan(base));
assert.equal(first.rootRef, alt.rootRef);
const funding = await fundWallet();
assert.deepEqual(
  first.transactions.map((t) => t.to.toLowerCase()),
  [suite.l1Dispatcher].map((x) => x.toLowerCase()),
);
const [deliver] = first.transactions;
const messageID = await compareGo(origin, first.rootRef, deliver);
const protectedData = encodeFunctionData({
  abi,
  functionName: "executeGenericOrRevert",
  args: decodeFunctionData({ abi, data: deliver.data }).args,
});
// The wallet signs only after rebuilding the plan on a fresh canonical view.
const signing = await withObjectFault(origin, missing(preferred), async (base) => {
  await checkPublicPlan(base, deliver, [alt.rootRef], [messageID], protectedData);
  const block = await l1.getBlock({ blockTag: "latest" });
  const fresh = await discoverStaticExecution(
    new URL(base),
    l1,
    config,
    { tree, epoch: 0n, nonce: 0n, width: 1n },
    undefined,
    block,
  );
  assert.equal(fresh.rootRef, alt.rootRef);
  assert.equal(fresh.transactions.length, 1);
  const [tx] = fresh.transactions;
  assert.equal(tx.to.toLowerCase(), deliver.to.toLowerCase());
  assert.equal(tx.data, deliver.data);
  assert.equal(tx.value, 0n);
  const call = {
    from: wallet.account.address,
    to: tx.to,
    data: tx.data,
    gas: toHex(terms.gas),
    maxFeePerGas: toHex(terms.maxFeePerGas),
    maxPriorityFeePerGas: toHex(terms.maxPriorityFeePerGas),
  };
  const at = { blockHash: block.hash, requireCanonical: true };
  const result = await l1.request({ method: "eth_call", params: [call, at] });
  return { call, at, result };
});
const execution = await send({
  to: signing.call.to,
  data: signing.call.data,
  value: "0x0",
  gas: BigInt(signing.call.gas),
  maxFeePerGas: BigInt(signing.call.maxFeePerGas),
  maxPriorityFeePerGas: BigInt(signing.call.maxPriorityFeePerGas),
});
const transaction = await l1.request({
  method: "eth_getTransactionByHash",
  params: [execution.transactionHash],
});
assert.equal(transaction.input, signing.call.data);
assert.equal(transaction.from.toLowerCase(), signing.call.from.toLowerCase());
assert.equal(transaction.to.toLowerCase(), signing.call.to.toLowerCase());
for (const term of Object.keys(terms))
  assert.equal(BigInt(transaction[term]), BigInt(signing.call[term]));
save("delivery-signing.json", { ...signing, transaction });

const { identity, digest, proof } = firstProof(execution, alt.rootIdentity);
const [opening] = decodeAbiParameters(rootProofCodec, proof);
assert.equal(opening.acceptedID, load("alternate.accepted.json").acceptedID);
const stored = await l1.readContract({
  address: suite.l1Dispatcher,
  abi,
  functionName: "authenticatedRoots",
  args: [identity],
});
assert.deepEqual(stored, [true, digest]);
assert.equal(proof, "0x" + readFileSync(file("static-stage/" + missing(alt))).toString("hex"));
const cached = await plan(origin);
assert.equal(cached.rootRef, preferred.rootRef);
assert.equal(cached.transactions.length, 1);
assert.notEqual(cached.transactions[0].data, deliver.data);
const replay = await send(cached.transactions[0]);
assert.equal(replay.logs.length, 0);
save("static-wallet-result.json", {
  rootRef: first.rootRef,
  unavailable: preferred.rootRef,
  account: wallet.account.address,
  funding,
  messageID,
  tree,
  acceptedID: opening.acceptedID,
  checkpoint: load("static-alternate-registration.json").id,
  firstEvidenceRef: digest,
  execution: execution.transactionHash,
  cached: replay.transactionHash,
  gasUsed: { execution: execution.gasUsed, cached: replay.gasUsed },
});
