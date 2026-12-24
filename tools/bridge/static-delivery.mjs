// Fresh-chain wallet acceptance. No Executor key or Metis RPC enters the wallet process.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { withObjectFault } from "./static-outage.mjs";
import { bridgeMessageID, envelopeType, bridgeRootIdentityID } from "@metisl2/sdk/bridge";
const exec = promisify(execFile);
import { readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  http,
  encodeAbiParameters,
  zeroHash,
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
  decodeAcceptedOpening,
  readRootRef,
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
const sources = load("sources.json");
const m = genesis.GenericBridge,
  instance = suite.outboxInstances.m2e;
const tree = bridgeTreeID({
  sourceDomain: instance.domain,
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
function readManifest(manifest) {
  const raw =
    "0x" +
    readFileSync(file("static-stage/v1/rootrefs/" + manifest.rootRef + ".bin")).toString("hex");
  const { identity } = readRootRef(raw);
  assert.equal(bridgeRootIdentityID(identity), manifest.rootIdentity);
  return identity;
}
function firstProof(receipt, manifest) {
  const events = parseEventLogs({
    abi,
    eventName: "RootAuthenticated",
    logs: receipt.logs.filter(
      (log) => log.address.toLowerCase() === suite.l1Dispatcher.toLowerCase(),
    ),
    strict: true,
  });
  assert.equal(events.length, 1);
  const { root, rootCount, proof } = events[0].args;
  const identity = readManifest(manifest);
  assert.equal(root, identity.root);
  assert.equal(rootCount, identity.rootGlobalCount);
  return { root, rootCount, proof, digest: keccak256(proof) };
}
const envelope = ({ sourceSender, messageType, payload }) =>
  encodeAbiParameters(envelopeType, [sourceSender, messageType, payload]);
const messages = (range) =>
  range.messages.map((entry, i) =>
    bridgeMessageID(instance.domain, range.startNonce + BigInt(i), envelope(entry)),
  );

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
    functionName,
    args: [[range], floor, requireAll],
  } = decodeFunctionData({ abi, data: tx.data });
  assert.equal(functionName, "executeMessages");
  assert.equal(range.startNonce, BigInt(nonce));
  assert.equal(range.messages.length, width);
  assert.equal(floor, 0n);
  assert.equal(requireAll, false);
  const canonicals = range.messages.map(envelope),
    aux = range.auxiliaryHashes;

  assert.equal(go.Transaction.To.toLowerCase(), tx.to.toLowerCase());
  assert.equal(go.Transaction.Data, tx.data);
  assert.deepEqual(go.Envelopes, canonicals);
  assert.deepEqual(go.Aux, aux);
  assert.deepEqual(go.MessageIDs, messages(range));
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
      args: [ranges],
    } = decodeFunctionData({ abi, data: tx.data });
    assert.equal(ranges.length, 2);
    assert.deepEqual(
      ranges.map((r) => r.startNonce),
      [0n, 2n],
    );
    const ids = ranges.flatMap(messages);
    assert.equal(new Set(ids).size, 3);
    await checkPublicPlan(origin, tx, multi.rootRefs, ids);
  }
  process.exit(0);
}
const preferred = load("static-manifest.json");
const missing = (m) => `v1/root-evidence/${m.evidence}.bin`;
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
    [missing(latest), /root evidence identity mismatch/],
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
  const [ranges] = decoded.args;
  assert.equal(ranges.length, 2);
  for (const [i, part] of ranges.entries()) {
    assert.equal(part.startNonce, BigInt(i));
    assert.deepEqual(part, calls[i].args[0][0]);
  }
  assert.equal(ranges[0].rootProof, "0x");
  const delivered = await send(multi.transactions.at(-1));
  const { proof } = firstProof(delivered, latest);
  assert.equal(proof, ranges[1].rootProof);
  const rangeReplay = await send(rangeTx);
  assert.equal(replay.logs.length, 0);
  assert.equal(rangeReplay.logs.length, 0);
  for (const id of [secondMessage, messageID])
    assert.deepEqual(
      await l1.readContract({
        address: suite.l1Dispatcher,
        abi,
        functionName: "result",
        args: [id],
      }),
      [1, 0n],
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
const current = readManifest(alt);
const already = await l1.readContract({
  address: suite.l1Dispatcher,
  abi,
  functionName: "authenticatedRoots",
  args: [current.rootGlobalCount, current.root],
});
assert.equal(already, zeroHash, "the pre-upgrade root must first authenticate after the upgrade");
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
  functionName: "executeMessages",
  args: [decodeFunctionData({ abi, data: deliver.data }).args[0], 0n, true],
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

const { rootCount, root, digest, proof } = firstProof(execution, alt);
const opening = decodeAcceptedOpening(proof);
assert.equal(opening.acceptedID, load("alternate.accepted.json").acceptedID);
assert.equal(
  await l1.readContract({
    address: suite.l1Dispatcher,
    abi,
    functionName: "authenticatedRoots",
    args: [rootCount, root],
  }),
  digest,
);
const staged = "0x" + readFileSync(file("static-stage/" + missing(alt))).toString("hex");
assert(staged.endsWith(proof.slice(2)));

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
