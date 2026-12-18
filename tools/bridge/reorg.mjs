import { readFileSync, writeFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { join } from "node:path";
import assert from "node:assert/strict";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  http,
  decodeFunctionData,
  encodeFunctionData,
  parseEventLogs,
  keccak256,
  encodeAbiParameters,
  zeroHash,
} from "viem";
import { bridgeMessageID, bridgeRootIdentityID } from "@metisl2/sdk/bridge";
import { rootProofCodec } from "@metisl2/sdk/static-execution";
import { businessOwner, upgradeOwner as prover } from "./accounts.mjs";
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
  ? load("static-execute-" + cfg.outboxInstances.m2e[0].id).data
  : (await source.getTransaction({ hash: load("static-wallet-result").execution })).input;
const dispatcher = cfg.l1Dispatcher,
  settlement = route.address;
const bridgeABI = artifact("L1BridgeDispatcher").abi,
  settlementABI = artifact("L1Settlement").abi;
const {
  args: [identity, proof, raw, aux],
} = decodeFunctionData({ abi: bridgeABI, data: delivery });
assert.equal(proof.acceptedID, record.acceptedID);
const root = bridgeRootIdentityID(identity),
  message = bridgeMessageID(raw);
const read = (name, address, functionName, ...args) =>
  publicClient.readContract({ address, abi: artifact(name).abi, functionName, args });
const atBridge = (method, ...args) => read("L1BridgeDispatcher", dispatcher, method, ...args);
const height = BigInt(record.height);
const accepted = async () =>
  (await read("L1Settlement", settlement, "readAcceptedRecord", height))[1];
const states = [];
const digests = new Set();
const start = Number(await publicClient.getBlockNumber());
async function discovery(head, tip, id, digest) {
  const manifest = load("static-" + cfg.outboxInstances.m2e[0].id);
  const repair = id === null && digests.size > 0;
  if (repair) {
    // Remove only the two fixture objects in this gate's disposable mirror.
    for (const key of [
      "first-proofs/" + [...digests][0] + ".bin",
      "rootrefs/" + manifest.rootRef + ".bin",
    ]) {
      execFileSync("aws", [
        "--endpoint-url",
        process.env.M7_MIRROR,
        "s3api",
        "delete-object",
        "--bucket",
        process.env.M7_BUCKET,
        "--key",
        "v1/" + key,
      ]);
      assert.equal(
        (await fetch(process.env.M7_MIRROR + "/" + process.env.M7_BUCKET + "/v1/" + key)).status,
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
  execFileSync(process.env.METIS_BRANCH_CHECK, ["-test.run=^TestBranchDiscovery$"], {
    env: { ...process.env, METIS_BRANCH_STATE: JSON.stringify(observation) },
    stdio: "inherit",
  });
  if (digest !== zeroHash) digests.add(digest);
  const pointers = [];
  for (const store of [process.env.M7_ORIGIN, process.env.M7_MIRROR]) {
    const base = store + "/" + process.env.M7_BUCKET + "/v1/";
    const epoch = base + "trees/" + manifest.tree + "/epochs/" + manifest.epoch + "/";
    const live = await fetch(epoch + "live.json");
    assert([200, 404].includes(live.status));
    const pointer = live.ok ? await live.json() : null;
    assert.equal(pointer?.rootRef, id === proof.acceptedID ? manifest.rootRef : undefined);
    pointers.push(pointer?.rootRef ?? null);
    assert.equal((await fetch(epoch + "latest.json")).status, 404);
    if (digests.size)
      assert.equal((await fetch(base + "rootrefs/" + manifest.rootRef + ".bin")).status, 200);
    for (const prior of digests) {
      const retained = await fetch(base + "first-proofs/" + prior + ".bin");
      assert.equal(retained.status, 200);
      assert.equal(keccak256(new Uint8Array(await retained.arrayBuffer())), prior);
    }
  }
  return pointers;
}
async function check(label, id, paid) {
  const head = await publicClient.getBlock();
  const tip = await read("L1Settlement", settlement, "latestAcceptedHeight");
  if (id === null) assert(tip < height);
  else {
    assert.equal(tip, height);
    assert.equal(await accepted(), id);
  }
  const [cached, digest] = await atBridge("authenticatedRoots", root);
  const outcome = await atBridge("outcomes", message);
  assert.equal(cached, paid);
  assert.equal(outcome, paid ? 1 : 0);
  if (!paid) assert.equal(digest, zeroHash);
  let balance, liability;
  if (asset) {
    balance = await read("DevelopmentERC20", cfg.l1Token, "balanceOf", businessOwner.address);
    liability = await read("L1BridgeEscrow", cfg.l1Escrow, "lockedPrincipal", cfg.l1Token);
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
const send = (to, data, account = businessOwner) =>
  wallet.sendTransaction({ to, account, data, gas: 6500000n });
const revert = async (snap) => assert.equal(await rpc("evm_revert", snap), true);
const fixture = artifact("BridgeSequence");
const wrapper = (
  await wait(
    wallet.deployContract({
      account: businessOwner,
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
    account: businessOwner,
    address: settlement,
    abi: settlementABI,
    functionName: "setProver",
    args: [wrapper, true],
  }),
);
const bad = encodeFunctionData({
  abi: bridgeABI,
  functionName: "execute",
  args: [identity, { ...proof, acceptedID: zeroHash }, raw, aux],
});
await wait(nested(bad), "reverted");
await check("rolled-back", null, false);
let base = await rpc("evm_snapshot");
const receipt = await wait(nested(delivery));
const logs = parseEventLogs({
  abi: bridgeABI,
  eventName: "FirstRootProof",
  logs: receipt.logs,
  strict: true,
});
assert.equal(logs.length, 1);
assert.equal(logs[0].args.proof, encodeAbiParameters(rootProofCodec, [proof]));
assert.equal(logs[0].args.digest, keccak256(logs[0].args.proof));
await check("same-transaction", proof.acceptedID, true);
await revert(base);
await check("both-orphaned", null, false);
await wait(send(dispatcher, delivery), "reverted");
base = await rpc("evm_snapshot");
await rpc("evm_setAutomine", false);
const first = await send(settlement, original.input, prover);
const second = await send(dispatcher, delivery);
await rpc("evm_mine");
await rpc("evm_setAutomine", true);
const a = await wait(first),
  b = await wait(second);
assert.equal(a.blockHash, b.blockHash);
assert(a.transactionIndex < b.transactionIndex);
await check("same-block", proof.acceptedID, true);
await revert(base);
base = await rpc("evm_snapshot");
await wait(send(settlement, original.input, prover));
const before = await rpc("evm_snapshot");
await wait(send(dispatcher, delivery));
await check("later-block", proof.acceptedID, true);
await revert(before);
await check("delivery-orphaned", proof.acceptedID, false);
await wait(send(dispatcher, delivery));
await check("redelivered", proof.acceptedID, true);
await revert(base);
// Only the isolated development fixture can pin a second public output for
// the same height. Keep the actual Batch, KZG openings and checkpoint.
const { args } = decodeFunctionData({ abi: settlementABI, data: original.input });
const prior = args[3].consensusStateRoot;
const changed = keccak256(prior);
assert.equal(record.publicValues.split(prior.slice(2)).length, 2);
const values = record.publicValues.replace(prior.slice(2), changed.slice(2));
const alternative = keccak256(values);
await wait(
  wallet.writeContract({
    account: businessOwner,
    address: route.rangeVerifier,
    abi: artifact("DevelopmentProofFixtures").abi,
    functionName: "pin",
    args: [values, alternative],
  }),
);
args[3].consensusStateRoot = changed;
args[4] = alternative;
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
      functionName: "execute",
      args: [identity, { ...proof, acceptedID: replacement }, raw, aux],
    }),
  ),
);
await check("replacement", replacement, true);
assert.notEqual(states.at(-1).digest, states[1].digest);
writeFileSync(
  join(work, range + "-branches.json"),
  stringifyProtocolJSON({ root, message, states }),
);
