// Driven by check.sh with a disposable, unlocked Anvil.
import { businessOwner } from "../bridge/accounts.mjs";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { createServer } from "node:http";
import assert from "node:assert/strict";
import { existsSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  encodeDeployData,
  encodeFunctionData,
  getContractAddress,
  parseAbi,
  zeroAddress,
  http,
  keccak256,
  stringToHex,
  zeroHash,
} from "viem";
import { bridgeSourceDomain } from "@metisl2/sdk/bridge";
import { deployLocal, productionProfile, run } from "./l1.mjs";
const vector = JSON.parse(readFileSync("spec/testvectors/da/settlement-profile.json"));
assert.deepEqual(productionProfile(vector, vector.history), {
  commitment: vector.commitment,
  profile: vector.profile,
});
const [work, url] = process.argv.slice(2);
const client = createPublicClient({ transport: http(url) });
const [deployer, upgradeOwner, owner] = await client.request({ method: "eth_accounts" });
const chainId = await client.getChainId();
const genesisHash = (await client.getBlock({ blockNumber: 0n })).hash;
const id = (name) => keccak256(stringToHex(name));
const network = id("network"),
  l2ChainId = 1088,
  l1OutboxInstance = id("e2m"),
  l2OutboxInstance = id("m2e");
const outboxDomain = bridgeSourceDomain({
  sourceChainId: BigInt(l2ChainId),
  sourceNetworkInstanceId: network,
  targetChainId: BigInt(chainId),
  targetNetworkInstanceId: genesisHash,
  outboxInstanceId: l2OutboxInstance,
  messageVersion: 1,
  commitmentVersion: 1,
  direction: 1,
});
const config = {
  chainId,
  genesisHash,
  network,
  hardfork: "osaka",
  nonce: 0,
  development: true,
  deployer,
  owner: deployer,
  upgradeOwner,
  historyInstance: id("history"),
  historyProfile: id("history profile"),
  slotsPerEpoch: 8,
  gloasEpoch: 100,
  settlementProfile: id("settlement"),
  outboxDomain,
  successorOutboxDomain: zeroHash,
  outboxActivationE: 0,
  anchor: ["block", "state", "execution", "storage"].map(id),
  profileStarts: [1],
  profiles: [id("source")],
  publishers: [deployer],
  provers: [owner],
};
const plan = (dir, config, stage = "settlement") =>
  run("plan", join(work, dir), { config, stage, url });
const broadcast = (dir) => run("broadcast", join(work, dir), { url, signing: ["--unlocked"] });
const record = (dir) => join(work, dir, "addresses.json");
await assert.rejects(
  plan("wrong-network", { ...config, genesisHash: zeroHash }),
  /wrong L1 genesis/,
);
await assert.rejects(plan("wrong-chain", { ...config, chainId: chainId + 1 }), /wrong L1 chain ID/);
await plan("stale", config);
// A changed initializer grant leaves the same deployed runtime at every predicted address.
await plan("changed-initializer", config);
const changedFile = join(work, "changed-initializer/plan.json");
const changed = JSON.parse(readFileSync(changedFile));
changed.config.publishers = [upgradeOwner];
writeFileSync(changedFile, JSON.stringify(changed));
await assert.rejects(broadcast("changed-initializer"), /planned transaction inputs changed/);
assert.equal(await client.getTransactionCount({ address: deployer }), 0);
await plan("development", config);
assert(!existsSync(record("development")));
const fixture = await broadcast("development");
await assert.rejects(broadcast("stale"), /stale deployer nonce/);
const nonce = () => client.getTransactionCount({ address: deployer, blockTag: "pending" });
const external = {
  ...config,
  nonce: await nonce(),
  development: false,
  owner,
  settlementProgram: {
    aggregationProgramID: id("aggregate program"),
    childProgramsCommitment: id("approved child program selection"),
    verificationKeyCommitment: id("aggregate verification key"),
    backendJournalSchema: id("journal schema"),
  },
};
const history = getContractAddress({ from: deployer, nonce: BigInt(external.nonce) + 1n });
external.settlementProfile = productionProfile(external, history).profile;
const adapter = JSON.parse(
  readFileSync("contracts/out/ProfiledVerifierFixture.sol/ProfiledVerifierFixture.json"),
);
const deployAdapter = async (profile) => {
  const hash = await client.request({
    method: "eth_sendTransaction",
    params: [
      {
        from: owner,
        data: encodeDeployData({
          abi: adapter.abi,
          bytecode: adapter.bytecode.object,
          args: [profile],
        }),
      },
    ],
  });
  const { contractAddress: address, status } = await client.waitForTransactionReceipt({ hash });
  assert.equal(status, "success");
  return { address, codeHash: keccak256(await client.getCode({ address })) };
};
external.rangeVerifier = await deployAdapter(external.settlementProfile);
const wrongProfileVerifier = await deployAdapter(config.settlementProfile);
await assert.rejects(
  plan("missing-program", { ...external, settlementProgram: undefined }),
  /production settlement program required/,
);
await assert.rejects(
  plan("development-verifier", { ...external, rangeVerifier: fixture.contracts.RangeVerifier }),
  /Foundry settlement failed/,
);
await assert.rejects(
  plan("wrong-range-profile", { ...external, rangeVerifier: wrongProfileVerifier }),
  /Foundry settlement failed/,
);
for (const [name, overrides] of Object.entries({
  source: { profiles: [id("wrong source")] },
  network: { network: id("wrong Metis network") },
  "history-profile": { historyProfile: id("wrong history profile") },
  "history-instance": { historyInstance: id("wrong history instance") },
  "history-fork": { gloasEpoch: external.gloasEpoch + 1 },
  "program-key": {
    settlementProgram: { ...external.settlementProgram, verificationKeyCommitment: zeroHash },
  },
  program: {
    settlementProgram: { ...external.settlementProgram, aggregationProgramID: id("wrong program") },
  },
})) {
  await assert.rejects(
    plan("wrong-" + name, { ...external, ...overrides }),
    /Foundry settlement failed/,
  );
}
await assert.rejects(
  plan("wrong-verifier", {
    ...external,
    rangeVerifier: { ...external.rangeVerifier, codeHash: zeroHash },
  }),
  /Foundry settlement failed/,
);
assert.equal(await nonce(), external.nonce);
const independent = await plan("external", external);
assert.equal(independent.ownerActions.length, 2);
await assert.rejects(broadcast("external"), /must call setDAPublisher/);
assert(!existsSync(record("external")));
const journal = join(
  work,
  "external/broadcast/DeployL1.s.sol",
  String(chainId),
  "settlement-latest.json",
);
const incomplete = JSON.parse(readFileSync(journal));
incomplete.receipts.pop();
const partial = join(work, "partial.json");
writeFileSync(partial, JSON.stringify(incomplete));
await assert.rejects(
  run("export", join(work, "external"), { url, file: partial }),
  /missing broadcast receipt/,
);
assert(!existsSync(record("external")));
for (const action of independent.ownerActions) {
  const hash = await client.request({
    method: "eth_sendTransaction",
    params: [{ from: owner, to: action.to, data: action.data }],
  });
  assert.equal((await client.waitForTransactionReceipt({ hash })).status, "success");
}
// Separate owner grants count only in a state with the approved governance still in place.
const transfer = async (next) => {
  const hash = await client.request({
    method: "eth_sendTransaction",
    params: [
      {
        from: owner,
        to: independent.contracts.Settlement.address,
        data: encodeFunctionData({
          abi: parseAbi(["function transferOwnership(address)"]),
          functionName: "transferOwnership",
          args: [next],
        }),
      },
    ],
  });
  assert.equal((await client.waitForTransactionReceipt({ hash })).status, "success");
};
await transfer(deployer);
await assert.rejects(run("export", join(work, "external"), { url }), /pending owner/);
assert(!existsSync(record("external")));
await transfer(zeroAddress);
const verified = await run("export", join(work, "external"), { url, file: journal });
assert(verified.contracts.RangeVerifier.reused);
for (const [base, deployed, offset] of [
  [0, fixture, 4],
  [external.nonce, verified, 3],
]) {
  const { HistoryRegistryImplementation, HistoryRegistry, Settlement } = deployed.contracts;
  for (const [entry, position] of [
    [HistoryRegistryImplementation, 0],
    [HistoryRegistry, 1],
    [Settlement, offset],
  ]) {
    assert.equal(
      entry.address.toLowerCase(),
      getContractAddress({ from: deployer, nonce: BigInt(base + position) }).toLowerCase(),
    );
  }
  assert.equal(HistoryRegistry.adminOwner.toLowerCase(), upgradeOwner.toLowerCase());
}
assert.deepEqual(await run("export", join(work, "external"), { url }), verified);
const productionPlanPath = join(work, "external", "plan.json");
const productionPlan = readFileSync(productionPlanPath);
const missingProgram = JSON.parse(productionPlan);
delete missingProgram.config.settlementProgram;
try {
  writeFileSync(productionPlanPath, JSON.stringify(missingProgram));
  await assert.rejects(
    run("export", join(work, "external"), { url }),
    /production settlement program required/,
  );
} finally {
  writeFileSync(productionPlanPath, productionPlan);
}
const factory = "0x4e59b44847b379578588920cA78FbF26c0B4956C";
const bridge = {
  ...config,
  nonce: await nonce(),
  l2ChainId,
  l1OutboxInstance,
  l2OutboxInstance,
  genesisHeight: 0,
  settlementDirectory: join(work, "development"),
  settlement: fixture.contracts.Settlement.address,
  epochCapacity: 3,
  maxTargetGas: 160000,
  maxDataBytes: 4096,
  baseFee: 1,
  perByteFee: 1,
  perGasFee: 1,
  issuanceWei: "1000000000000000000",
  receiverCodeHash: id("receiver"),
  outboxCodeHash: id("outbox"),
  factoryCodeHash: keccak256(await client.getCode({ address: factory })),
  funding: { upgradeOwnerWei: 7, backingWei: 29 },
};
for (const [field, value, message] of [
  ["anchor", [id("different allocation"), ...bridge.anchor.slice(1)], /settlement anchor/],
  ["profiles", [id("different profile")], /settlement source profiles/],
  ["profileStarts", [2], /settlement source profile schedule/],
  ["outboxActivationE", 42, /settlement activation height/],
]) {
  await assert.rejects(plan("wrong-" + field, { ...bridge, [field]: value }, "bridge"), message);
}
await plan("bridge-fixtures", bridge, "bridge");
const suite = await broadcast("bridge-fixtures");
const afterBridge = await nonce();
const retryBridge = await deployLocal("bridge", join(work, "bridge-fixtures"), bridge, url, []);
assert.deepEqual(retryBridge.record, suite);
assert.equal(await nonce(), afterBridge);
assert.equal(
  await client.readContract({
    address: suite.contracts.METIS.address,
    abi: parseAbi(["function balanceOf(address) view returns (uint256)"]),
    functionName: "balanceOf",
    args: [suite.contracts.Escrow.address],
  }),
  29n,
);
const full = {
  ...bridge,
  development: false,
  nonce: await nonce(),
  settlementDirectory: join(work, "external"),
  settlement: verified.contracts.Settlement.address,
  metis: suite.contracts.METIS,
};
await assert.rejects(
  plan(
    "bridge-development-route",
    {
      ...full,
      settlementDirectory: join(work, "development"),
      settlement: fixture.contracts.Settlement.address,
    },
    "bridge",
  ),
  /production bridge requires a bound production Settlement Profile/,
);
await plan("bridge", full, "bridge");
const result = await broadcast("bridge");
assert(result.contracts.NativeTransfer.reused && result.contracts.METIS.reused);
assert(!("DevelopmentERC20" in result.contracts));
assert.deepEqual(result.contracts.Settlement, verified.contracts.Settlement);
// Disconnect the submission path after one mined transaction. Foundry must resume
// from the confirmed prefix and keep its original creation receipt.
const recovery = join(work, "recovery");
const recoveryNonce = await nonce();
const recoveryConfig = {
  ...config,
  nonce: recoveryNonce,
  funding: { relay: owner, relayWei: 19, registrar: upgradeOwner, registrarWei: 23 },
};
const balanceBefore = await client.getBalance({ address: owner });
await plan("recovery", recoveryConfig);
let sent = 0;

const proxy = createServer(async (req, res) => {
  const chunks = [];
  for await (const chunk of req) chunks.push(chunk);
  const body = Buffer.concat(chunks);
  const message = JSON.parse(body);
  res.setHeader("content-type", "application/json");
  if (message.method === "eth_sendRawTransaction" && sent++ > 0) {
    res.end(
      JSON.stringify({
        jsonrpc: "2.0",
        id: message.id,
        error: { code: -32000, message: "injected submission interruption" },
      }),
    );
    return;
  }
  const upstream = await fetch(url, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body,
  });
  res.end(await upstream.text());
});
proxy.listen(0, "127.0.0.1");
await once(proxy, "listening");
try {
  const interruptBroadcast = async () => {
    const child = spawn(
      process.execPath,
      [
        "tools/deployment/l1.mjs",
        "broadcast",
        recovery,
        "--private-key",
        "0x" + Buffer.from(businessOwner.getHdKey().privateKey).toString("hex"),
        "--slow",
      ],
      {
        env: { ...process.env, L1_RPC_URL: "http://127.0.0.1:" + proxy.address().port },
        stdio: "inherit",
      },
    );
    return (await once(child, "exit"))[0];
  };
  assert.notEqual(await interruptBroadcast(), 0);
  assert.equal(await nonce(), recoveryNonce + 1);
  assert(!existsSync(record("recovery")));
  const partialJournal = join(
    recovery,
    "broadcast/DeployL1.s.sol",
    String(chainId),
    "settlement-latest.json",
  );
  const first = JSON.parse(readFileSync(partialJournal)).transactions[0].hash;
  assert(first);
  const retry = () =>
    deployLocal("settlement", recovery, recoveryConfig, url, [
      "--private-key",
      "0x" + Buffer.from(businessOwner.getHdKey().privateKey).toString("hex"),
      "--slow",
    ]);
  await retry();
  const completedNonce = await nonce();
  await retry();
  assert.equal(await nonce(), completedNonce);
  assert.equal(await client.getBalance({ address: owner }), balanceBefore + 19n);
  const recovered = JSON.parse(readFileSync(record("recovery")));
  assert.equal(recovered.contracts.HistoryRegistryImplementation.transactionHash, first);
  assert.notEqual(recovered.contracts.HistoryRegistry.transactionHash, first);
  assert.equal(
    recovered.contracts.HistoryRegistry.implementation.toLowerCase(),
    recovered.contracts.HistoryRegistryImplementation.address.toLowerCase(),
  );
} finally {
  proxy.close();
}
console.log(
  "Verified external governance, dependency reuse, fail-closed plans, receipt export and interrupted broadcast recovery.",
);
