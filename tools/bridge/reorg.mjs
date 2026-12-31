import { readFileSync, writeFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { join } from "node:path";
import assert from "node:assert/strict";
import {
  concatHex,
  createPublicClient,
  createWalletClient,
  defineChain,
  http,
  decodeFunctionData,
  encodeFunctionData,
  parseEventLogs,
  keccak256,
  size,
  sliceHex,
  stringToHex,
  zeroHash,
} from "viem";
import { messageIdentity } from "@metisl2/sdk/bridge";
import {
  encodeAcceptedOpening,
  decodeAcceptedOpening,
  readRootRef,
} from "@metisl2/sdk/static-execution";
import { deployer, upgradeOwner, prover } from "./accounts.mjs";
import { batchCommitment } from "@metisl2/sdk/settlement";
import { settlementConfig } from "../deployment/l1.mjs";
import { stringifyProtocolJSON } from "../da/protocol-json.mjs";

const [work, range, url] = process.argv.slice(2);
const load = (name) => JSON.parse(readFileSync(join(work, name + ".json")));
const artifact = (name) =>
  JSON.parse(readFileSync("contracts/out/" + name + ".sol/" + name + ".json"));
const { el1 } = load("sources"),
  cfg = load("bridge"),
  route = load("route"),
  record = load(range + ".accepted");
const source = createPublicClient({ transport: http(el1) });
const chain = defineChain({
  id: 754157,
  name: "Local bridge fork",
  nativeCurrency: { name: "ETH", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [url] } },
});
const publicClient = createPublicClient({
  chain,
  transport: http(url),
  cacheTime: 0,
  pollingInterval: 100,
});
const rpc = (method, ...params) => publicClient.request({ method, params });
assert.match(await rpc("web3_clientVersion"), /anvil/i);
const wallet = createWalletClient({ chain, transport: http(url) });
const original = await source.getTransaction({ hash: record.transactionHash });
assert.equal(original.from.toLowerCase(), prover.address.toLowerCase());
const asset = range === "asset-return";
const delivery = asset
  ? load("static-execute-0").data
  : (await source.getTransaction({ hash: load("static-wallet-result").execution })).input;
const dispatcher = cfg.l1Dispatcher,
  settlement = route.address;
const bridgeABI = artifact("L1BridgeDispatcher").abi,
  settlementABI = artifact("L1Settlement").abi;
const {
  functionName,
  args: [[part], gasFloor, requireAll],
} = decodeFunctionData({ abi: bridgeABI, data: delivery });
assert.equal(functionName, "executeMessages");
const proof = decodeAcceptedOpening(part.rootProof);
assert.equal(proof.acceptedID, record.acceptedID);
const manifest = load(asset ? "static-0" : "static-alternate");
const { identity } = readRootRef(
  "0x" +
    readFileSync(join(work, "static-stage/v1/rootrefs/" + manifest.rootRef + ".bin")).toString(
      "hex",
    ),
);
assert.equal(identity.rootGlobalCount, part.rootCount);
assert.equal(identity.sourceDomain, cfg.outboxInstances.m2e.domain);
const root = identity.root;
const { sourceSender, messageType, payload } = part.messages[0];
const message = messageIdentity(
  identity.sourceDomain,
  part.startNonce,
  sourceSender,
  messageType,
  payload,
);
const replacementArgs = (acceptedID) => [
  [{ ...part, rootProof: encodeAcceptedOpening({ ...proof, acceptedID }) }],
  gasFloor,
  requireAll,
];

const read = (name, address, functionName, ...args) =>
  publicClient.readContract({ address, abi: artifact(name).abi, functionName, args });
const atBridge = (method, ...args) => read("L1BridgeDispatcher", dispatcher, method, ...args);
const height = BigInt(record.height);
const status = async (id) => (await atBridge("result", id))[0];
const cache = () => atBridge("authenticatedRoots", part.rootCount, root);
// Both sibling records cover the same published Batch and ordered list.
const { args } = decodeFunctionData({ abi: settlementABI, data: original.input });
const claim = args[1];
assert.deepEqual(claim.batches, [load(range + ".batch").ID]);
const batch = batchCommitment(claim.batches);
assert.equal(args[0], record.proofConfigHash);
// Compare the mined RangeAccepted fields with the independently reconstructed
// public inputs. The indexed AcceptedID and BatchCommitment are outside log.data.
const acceptance = await source.getTransactionReceipt({ hash: original.hash });
const [event] = parseEventLogs({
  abi: settlementABI,
  eventName: "RangeAccepted",
  logs: acceptance.logs.filter((log) => log.address.toLowerCase() === settlement.toLowerCase()),
  strict: true,
});
assert.equal(event.args.acceptedID, proof.acceptedID);
assert.equal(event.args.batchCommitment, batch);
assert.deepEqual(event.args.batches, claim.batches);
assert.equal(size(event.data), (25 + claim.batches.length) * 32);
assert.equal(size(record.publicValues), 896);
assert.equal(sliceHex(event.data, 64, 384), sliceHex(record.publicValues, 256, 576));
assert.equal(sliceHex(event.data, 384, 704), sliceHex(record.publicValues, 576));
assert.equal(event.args.proofConfigHash, sliceHex(record.publicValues, 64, 96));
const encodedRecord = concatHex([
  batch,
  event.args.proofConfigHash,
  sliceHex(event.data, 384, 704),
]);
assert.equal(size(encodedRecord), 384);
assert.equal(
  keccak256(
    concatHex([
      keccak256(stringToHex("METIS_ACCEPTED_V1")),
      route.network,
      route.instance,
      encodedRecord,
    ]),
  ),
  proof.acceptedID,
);
const accepted = async () => {
  const [entry, id] = await read("L1Settlement", settlement, "readAcceptedRecord", height);
  assert.equal(entry.batchCommitment, batch);
  assert.equal(entry.proofConfigHash, sliceHex(record.publicValues, 64, 96));
  return id;
};
const historyVersion = await read(
  "HistoryRegistry",
  route.registry,
  "checkpointVersions",
  sliceHex(record.publicValues, 224, 256),
);
assert.equal(historyVersion, record.registeredHistoryVersion);
const config = (hash) => read("L1Settlement", settlement, "proofConfigs", hash);
const prefix = (version) => read("L1Settlement", settlement, "scheduleCommitments", version);
const initial = await config(record.proofConfigHash);
assert.deepEqual(initial.slice(1), [1, historyVersion, true]);
assert.equal(record.proofConfigHash, sliceHex(record.publicValues, 64, 96));
assert.equal(await prefix(1), sliceHex(record.publicValues, 96, 128));
assert.equal(sliceHex(record.publicValues, 128, 160), batch);
const states = [];
const digests = new Set();
const start = Number(await publicClient.getBlockNumber());
async function discovery(head, tip, id, digest) {
  const repair = id === null && digests.size > 0;
  if (repair) {
    // Remove only the two fixture objects in this gate's disposable bucket.
    for (const key of [
      "first-proofs/" + [...digests][0] + ".bin",
      "rootrefs/" + manifest.rootRef + ".bin",
    ]) {
      execFileSync("aws", [
        "--endpoint-url",
        process.env.M7_ORIGIN,
        "s3api",
        "delete-object",
        "--bucket",
        process.env.M7_BUCKET,
        "--key",
        "v1/" + key,
      ]);
      assert.equal(
        (await fetch(process.env.M7_ORIGIN + "/" + process.env.M7_BUCKET + "/v1/" + key)).status,
        404,
      );
    }
  }
  const observation = {
    repair,
    work,
    rpc: url,
    from: start,
    tip: Number(tip),
    height: Number(height),
    digest,
    original: proof.acceptedID,
    block: head.hash,
    manifest,
  };
  execFileSync(
    process.execPath,
    ["tools/run-go-tests.mjs", "TestBranchDiscovery", "--", process.env.METIS_BRANCH_CHECK],
    {
      env: { ...process.env, METIS_BRANCH_STATE: JSON.stringify(observation) },
      stdio: "inherit",
    },
  );
  if (digest !== zeroHash) digests.add(digest);
  const base = process.env.M7_ORIGIN + "/" + process.env.M7_BUCKET + "/v1/";
  const epoch = base + "trees/" + manifest.tree + "/epochs/" + manifest.epoch + "/";
  const live = await fetch(epoch + "live.json");
  assert([200, 404].includes(live.status));
  const pointer = live.ok ? await live.json() : null;
  assert.equal(pointer?.rootRef, id === proof.acceptedID ? manifest.rootRef : undefined);
  assert.equal((await fetch(epoch + "latest.json")).status, 404);
  if (digests.size)
    assert.equal((await fetch(base + "rootrefs/" + manifest.rootRef + ".bin")).status, 200);
  for (const prior of digests) {
    const retained = await fetch(base + "first-proofs/" + prior + ".bin");
    assert.equal(retained.status, 200);
    assert.equal(keccak256(new Uint8Array(await retained.arrayBuffer())), prior);
  }
  return pointer?.rootRef ?? null;
}
async function assetFunds() {
  return {
    balance: await read("DevelopmentERC20", cfg.l1Token, "balanceOf", deployer.address),
    liability: await read("L1BridgeEscrow", cfg.l1Escrow, "lockedERC20", cfg.l1Token),
  };
}
async function check(label, id, paid) {
  const head = await publicClient.getBlock();
  const tip = await read("L1Settlement", settlement, "latestAcceptedHeight");
  if (id === null) assert(tip < height);
  else {
    assert.equal(tip, height);
    assert.equal(await accepted(), id);
  }
  const digest = await cache(),
    cached = digest !== zeroHash;
  const outcome = await status(message);
  assert.equal(cached, paid);
  assert.equal(outcome, paid ? 1 : 0);
  if (!paid) assert.equal(digest, zeroHash);
  let balance, liability;
  if (asset) {
    ({ balance, liability } = await assetFunds());
    if (states.length) {
      const delta = paid ? 4566n : 0n;
      assert.equal(balance, states[0].balance + delta);
      assert.equal(liability, states[0].liability - delta);
    }
  }
  const live = asset ? await discovery(head, tip, id, digest) : undefined;
  states.push({
    label,
    live,
    block: head.hash,
    tip,
    id,
    cached,
    digest,
    outcome,
    balance,
    liability,
  });
}
const wait = async (hash, status = "success") => {
  const r = await publicClient.waitForTransactionReceipt({ hash: await hash });
  assert.equal(r.status, status);
  return r;
};
const send = (to, data, account = deployer) =>
  wallet.sendTransaction({ to, account, data, gas: 6500000n });
// Use the same valid calldata as the successful transaction in each direction.
async function expectUnauthorized(account, data) {
  const { functionName, args } = decodeFunctionData({ abi: settlementABI, data });
  await assert.rejects(
    publicClient.simulateContract({
      address: settlement,
      abi: settlementABI,
      account,
      functionName,
      args,
    }),
    (error) =>
      error.walk((e) => e.data?.errorName === "Unauthorized")?.data?.errorName === "Unauthorized",
  );
}
const revert = async (snap) => assert.equal(await rpc("evm_revert", snap), true);
const fixture = artifact("BridgeSequence");
const wrapper = (
  await wait(
    wallet.deployContract({
      account: deployer,
      abi: fixture.abi,
      bytecode: fixture.bytecode.object,
    }),
  )
).contractAddress;
const nested = (data) =>
  send(
    wrapper,
    encodeFunctionData({
      abi: fixture.abi,
      functionName: "run",
      args: [settlement, original.input, dispatcher, data],
    }),
  );
await wait(nested(delivery), "reverted");
await wait(
  wallet.writeContract({
    account: deployer,
    address: settlement,
    abi: settlementABI,
    functionName: "setProver",
    args: [wrapper, true],
  }),
);
const bad = encodeFunctionData({
  abi: bridgeABI,
  functionName: "executeMessages",
  args: replacementArgs(zeroHash),
});
await wait(nested(bad), "reverted");
await check("rolled-back", null, false);
let base = await rpc("evm_snapshot");
const receipt = await wait(nested(delivery));
const logs = parseEventLogs({
  abi: bridgeABI,
  eventName: "RootAuthenticated",
  logs: receipt.logs,
  strict: true,
});
assert.equal(logs.length, 1);
assert.equal(logs[0].args.proof, part.rootProof);
assert.equal(logs[0].args.root, root);
assert.equal(logs[0].args.rootCount, part.rootCount);
assert.equal(await cache(), keccak256(logs[0].args.proof));
await check("same-transaction", proof.acceptedID, true);
await revert(base);
await check("both-orphaned", null, false);
await wait(send(dispatcher, delivery), "reverted");
base = await rpc("evm_snapshot");
await expectUnauthorized(upgradeOwner, original.input);
await rpc("evm_setAutomine", false);
const first = await send(settlement, original.input, prover);
const second = await send(dispatcher, delivery);
await rpc("evm_mine");
await rpc("evm_setAutomine", true);
const a = await wait(first),
  b = await wait(second);
assert.equal(a.from.toLowerCase(), prover.address.toLowerCase());
assert.equal(a.blockHash, b.blockHash);
assert(a.transactionIndex < b.transactionIndex);
await check("same-block", proof.acceptedID, true);
await revert(base);
base = await rpc("evm_snapshot");
await wait(send(settlement, original.input, prover));
const beforeDelivery = await rpc("evm_snapshot");
await wait(send(dispatcher, delivery));
await check("later-block", proof.acceptedID, true);
await revert(beforeDelivery);
await check("delivery-orphaned", proof.acceptedID, false);
let assetBatch;
if (asset) {
  // Retain the receipts and all three outcomes before discarding this branch.
  // The main chain keeps nonce 1 for the separate refund.
  const snap = await rpc("evm_snapshot");
  const plan = load("delivery-plan-asset-return");
  const observe = async () => ({
    ...(await assetFunds()),
    status: await Promise.all(plan.ids.map(status)),
  });
  const before = await observe();
  assert.deepEqual(before.status, [0, 0, 0]);
  assert.equal(before.balance, states[0].balance);
  assert.equal(before.liability, states[0].liability);
  const receipt = await wait(send(dispatcher, plan.data));
  const delivered = parseEventLogs({
    abi: bridgeABI,
    eventName: "MessageExecuted",
    logs: receipt.logs,
    strict: true,
  });
  const messageIDs = delivered.map((e) => e.args.messageId);
  assert.deepEqual(messageIDs, plan.ids);
  const after = await observe();
  const released = 4566n + 127n + 1n;
  assert.deepEqual(after.status, [1, 1, 1]);
  assert.equal(after.balance, before.balance + released);
  assert.equal(after.liability, before.liability - released);
  const repeatReceipt = await wait(send(dispatcher, plan.data));
  assert.equal(repeatReceipt.logs.length, 0);
  const afterRepeat = await observe();
  assert.deepEqual(afterRepeat, after);
  // The transactions disappear with this branch. Receipts do not contain calldata.
  const transactions = [];
  for (const mined of [receipt, repeatReceipt]) {
    const tx = await rpc("eth_getTransactionByHash", mined.transactionHash);
    assert.equal(tx.hash, mined.transactionHash);
    assert.equal(tx.blockHash, mined.blockHash);
    assert.equal(tx.to.toLowerCase(), plan.to.toLowerCase());
    assert.equal(tx.from.toLowerCase(), mined.from.toLowerCase());
    assert.equal(tx.input, plan.data);
    transactions.push(tx);
  }
  await revert(snap);
  const afterRevert = await observe();
  assert.deepEqual(afterRevert, before);
  assetBatch = {
    messageIDs,
    transactions,
    receipt,
    repeatReceipt,
    before,
    after,
    afterRepeat,
    afterRevert,
  };
}
// On a separate branch, activate V2 and V3 before the first use of the
// already accepted V1 root. The original nine rollback observations below
// remain on their unchanged schedule.
const scheduleBranch = await rpc("evm_snapshot");
const schedule = await exerciseHistoricalRoot();
await revert(scheduleBranch);
await wait(send(dispatcher, delivery));
await check("redelivered", proof.acceptedID, true);
await revert(base);
// Only the isolated development fixture can pin a second public output for
// the same height. Preserve the Batch list, publication digest and checkpoint.
const prior = claim.post.consensusStateRoot;
const changed = keccak256(prior);
assert.equal(record.publicValues.split(prior.slice(2)).length, 2);
const values = record.publicValues.replace(prior.slice(2), changed.slice(2));
const alternative = keccak256(values);
await wait(
  wallet.writeContract({
    account: deployer,
    address: initial[0],
    abi: artifact("DevelopmentProofFixtures").abi,
    functionName: "pin",
    args: [values, alternative],
  }),
);
claim.post.consensusStateRoot = changed;
args[2] = alternative;
await wait(
  send(
    settlement,
    encodeFunctionData({ abi: settlementABI, functionName: "acceptRange", args }),
    prover,
  ),
);
const replacement = await accepted();
assert.notEqual(replacement, proof.acceptedID);
await wait(send(dispatcher, delivery), "reverted");
await check("old-proof-rejected", replacement, false);
await wait(
  send(
    dispatcher,
    encodeFunctionData({
      abi: bridgeABI,
      functionName: "executeMessages",
      args: replacementArgs(replacement),
    }),
  ),
);
await check("replacement", replacement, true);
assert.notEqual(states.at(-1).digest, states[1].digest);
writeFileSync(
  join(work, range + "-branches.json"),
  stringifyProtocolJSON({ root, message, schedule, states, assetBatch }),
);

// Only the historical V1 proof has been pinned. The later development
// verifiers are distinct and have no fixtures for the original record.
async function exerciseHistoricalRoot() {
  const deployment = artifact("DevelopmentProofFixtures");
  const activations = [];
  const first = (await publicClient.getBlock()).timestamp + 1000n;
  const plan = load("settlement-deployment/plan").config;
  for (const version of [2, 3]) {
    const timestamp = first + BigInt(version);
    const verifier = (
      await wait(
        wallet.deployContract({
          account: deployer,
          abi: deployment.abi,
          bytecode: deployment.bytecode.object,
        }),
      )
    ).contractAddress;
    plan.upgradeVersions.push(version);
    plan.upgradeTimestamps.push(String(timestamp));
    const { proofConfigHash: configHash } = settlementConfig(plan, version);
    const approve = encodeFunctionData({
      abi: settlementABI,
      functionName: "approveProofConfig",
      args: [version, historyVersion, { verifier, configHash }, zeroHash],
    });
    await wait(send(settlement, approve), "reverted");
    await expectUnauthorized(prover, approve);
    const approval = await wait(send(settlement, approve, upgradeOwner));
    assert.equal(approval.from.toLowerCase(), upgradeOwner.address.toLowerCase());
    const append = encodeFunctionData({
      abi: settlementABI,
      functionName: "appendUpgrade",
      args: [{ version, timestamp }, configHash],
    });
    await wait(send(settlement, append), "reverted");
    await expectUnauthorized(prover, append);
    const installed = await wait(send(settlement, append, upgradeOwner));
    assert.equal(installed.from.toLowerCase(), upgradeOwner.address.toLowerCase());
    const [active, v, h, enabled] = await config(configHash);
    assert.equal(active.toLowerCase(), verifier.toLowerCase());
    assert.deepEqual([v, h, enabled], [version, historyVersion, true]);
    activations.push({
      version,
      timestamp,
      verifier,
      configHash,
      prefix: await prefix(version),
      approval: approval.transactionHash,
      append: installed.transactionHash,
    });
  }
  await rpc("evm_setNextBlockTimestamp", Number(activations.at(-1).timestamp));
  await rpc("evm_mine");
  assert.equal(
    await read("L1Settlement", settlement, "versionAt", (await publicClient.getBlock()).timestamp),
    3,
  );
  assert.deepEqual(await config(record.proofConfigHash), initial);
  assert.equal(await prefix(1), sliceHex(record.publicValues, 96, 128));
  assert.equal(await prefix(2), activations[0].prefix);
  assert.equal(await accepted(), proof.acceptedID);
  assert.equal(await cache(), zeroHash);
  assert.equal(await status(message), 0);
  const balance = () => read("DevelopmentERC20", cfg.l1Token, "balanceOf", deployer.address);
  const locked = () => read("L1BridgeEscrow", cfg.l1Escrow, "lockedERC20", cfg.l1Token);
  const paid = await wait(send(dispatcher, delivery));
  const digest = await cache(),
    cached = digest !== zeroHash;
  assert.equal(cached, true);
  assert.equal(digest, keccak256(part.rootProof));
  const replay = await wait(send(dispatcher, delivery));
  assert.equal(replay.logs.length, 0);
  assert.equal(await status(message), 1);
  if (asset) {
    assert.equal(await balance(), states[0].balance + 4566n);
    assert.equal(await locked(), states[0].liability - 4566n);
  }
  return {
    activations,
    acceptedID: proof.acceptedID,
    proofConfigHash: record.proofConfigHash,
    digest,
    delivery: paid.transactionHash,
    replay: replay.transactionHash,
    principal: asset ? 4566n : 0n,
  };
}
