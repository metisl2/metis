// Reopen the actual source immediately before refund payment and request both historical target views.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  decodeFunctionData,
  createWalletClient,
  defineChain,
  http,
  parseAbi,
  parseEther,
  toHex,
  toFunctionSelector,
} from "viem";
import { privateKeyToAccount, generatePrivateKey } from "viem/accounts";
import { accountStorageRoot } from "@metisl2/sdk/outbox-opening";
import { businessOwner } from "./accounts.mjs";
import { withWalletFork } from "./wallet-fork.mjs";
const [work, l2RPC] = process.argv.slice(2);
const file = (p) => join(work, p),
  load = (p) => JSON.parse(readFileSync(file(p)));
const cfg = load("bridge.json"),
  source = load("sources.json").el1,
  id = load("asset-result.json").refundedMessage;
const client = createPublicClient({ transport: http(source) });
const abi = parseAbi([
  "event PrincipalRefunded(bytes32 indexed messageID,address indexed refundRecipient,uint256 amount)",
]);
const logs = await client.getLogs({
  address: cfg.l1Dispatcher,
  event: abi[0],
  args: { messageID: id },
  fromBlock: BigInt(cfg.l1HubFromBlock),
  toBlock: "latest",
  strict: true,
});
assert.equal(logs.length, 1);
const receipt = logs[0],
  chainID = await client.getChainId();
await withWalletFork(source, receipt.blockNumber - 1n, chainID, async (rpc, scratch) => {
  const route = join(scratch, "route.json");
  writeFileSync(route, JSON.stringify({ ...cfg, l1RPC: rpc, l2RPC }));
  const wallet = createWalletClient({
    account: privateKeyToAccount(generatePrivateKey()),
    chain: defineChain({
      id: chainID,
      name: "Source refund",
      nativeCurrency: { name: "Ether", symbol: "ETH", decimals: 18 },
      rpcUrls: { default: { http: [rpc] } },
    }),
    transport: http(rpc),
  });
  const fork = createPublicClient({ transport: http(rpc) });
  const gasFunding = await wallet.sendTransaction({
    account: businessOwner,
    to: wallet.account.address,
    value: parseEther("0.02"),
  });
  assert.equal(
    (await fork.waitForTransactionReceipt({ hash: gasFunding, pollingInterval: 100 })).status,
    "success",
  );
  const request = (range, indexed) => {
    const { height, acceptedID } = load(range + ".accepted.json");
    const cmd = ["tools/bridge/prepare-refund.mjs", route, "e2m", id, String(height), acceptedID];
    if (indexed) cmd.push(file("refund-index"));
    return JSON.parse(execFileSync("node", cmd, { encoding: "utf8" }));
  };
  for (const indexed of [true, false])
    assert.deepEqual(request("asset-minted", indexed), {
      status: "no-cancellation-at-anchor",
      messageID: id,
    });
  const plan = request("asset-return", true);
  assert.equal(plan.status, "eligible");
  assert.equal(plan.amount, String(receipt.args.amount));
  assert.equal(plan.recipient.toLowerCase(), receipt.args.refundRecipient.toLowerCase());
  assert.notEqual(wallet.account.address.toLowerCase(), plan.recipient.toLowerCase());
  const send = async () => {
    const hash = await wallet.sendTransaction({
      to: plan.to,
      data: plan.data,
      value: BigInt(plan.value),
      gas: 1000000n,
    });
    return fork.waitForTransactionReceipt({ hash, pollingInterval: 100 });
  };
  const paid = await send();
  assert.equal(paid.status, "success");
  const payments = await fork.getLogs({
    address: cfg.l1Dispatcher,
    event: abi[0],
    args: { messageID: id },
    blockHash: paid.blockHash,
    strict: true,
  });
  assert.equal(payments.length, 1);
  assert.deepEqual(payments[0].args, receipt.args);
  assert.deepEqual(request("asset-return", true), { status: "paid", messageID: id });
  const repeated = await send();
  assert.equal(repeated.status, "reverted");
  writeFileSync(
    file("refund-wallet-result.json"),
    JSON.stringify({
      messageID: id,
      pendingAnchor: load("asset-minted.accepted.json").acceptedID,
      eligibleAnchor: load("asset-return.accepted.json").acceptedID,
      amount: plan.amount,
      recipient: plan.recipient,
      original: receipt.transactionHash,
      paid: paid.transactionHash,
      duplicate: repeated.transactionHash,
    }),
  );
});

// The business owner cannot change the implementation trusted by the bridge.
const adminABI = parseAbi([
  "function upgradeAndCall(address,address,bytes)",
  "error OwnableUnauthorizedAccount(address)",
]);
await assert.rejects(
  client.simulateContract({
    account: businessOwner,
    address: load("bridge-deployment/addresses.json").contracts.Dispatcher.admin,
    abi: adminABI,
    functionName: "upgradeAndCall",
    args: [
      cfg.l1Dispatcher,
      load("bridge-deployment/plan.json").contracts.DispatcherImplementation.address,
      "0x",
    ],
  }),
  (error) =>
    error.walk((e) => e.data?.errorName === "OwnableUnauthorizedAccount")?.data.args[0] ===
    businessOwner.address,
);

// Reopen the same pinned Dispatcher under each actual applied origin.
const l2 = createPublicClient({ transport: http(l2RPC) });
const readJSON = (path) => JSON.parse(readFileSync(path));
const { L1Origin, L2Outbox, L2BridgeDispatcher } =
  readJSON("spec/protocol/v1.json").SystemAddresses;
const box = readJSON("contracts/out/L2Outbox.sol/L2Outbox.json");
const origin = {
  address: L1Origin,
  abi: readJSON("contracts/out/L1Origin.sol/L1Origin.json").abi,
};
const rows = [];
let activationAccount;
const invalid = (error) =>
  error.walk(
    (e) => e.data?.errorName === "InvalidProof" || e.data === toFunctionSelector("InvalidProof()"),
  ) != null;
for (const step of ["asset-activate-l2", "asset-retire", "asset-refund-l2"]) {
  const blockNumber = BigInt(load(step + ".receipts.json")[0].Receipt.blockNumber);
  const applied = await l2.readContract({ ...origin, functionName: "latest", blockNumber });
  const originID = await l2.readContract({
    ...origin,
    functionName: "identity",
    args: [applied],
  });
  const at = { blockHash: applied.blockHash, requireCanonical: true };
  const p = await client.getProof({
    ...at,
    address: cfg.l1Dispatcher,
    storageKeys: [],
  });
  assert.equal(p.codeHash, cfg.Receiver.CodeHash);
  const proof = p.accountProof;
  assert.equal(
    await accountStorageRoot(applied.stateRoot, cfg.l1Dispatcher, cfg.Receiver.CodeHash, proof),
    p.storageHash,
  );
  if (step === "asset-activate-l2") activationAccount = proof;
  if (step === "asset-refund-l2") {
    assert.equal(originID, load("asset-refund-l2.json").originID);
    const { transactionHash } = load(step + ".receipts.json")[0].Receipt;
    const tx = await l2.getTransaction({ hash: transactionHash });
    const abi = readJSON("contracts/out/L2BridgeDispatcher.sol/L2BridgeDispatcher.json").abi;
    const { functionName, args } = decodeFunctionData({ abi, data: tx.input });
    assert.equal(functionName, "refundAsset");
    assert.equal(args[3], originID);
    assert.deepEqual(args[4].account, proof);
    const call = { address: L2BridgeDispatcher, abi, functionName, args };
    // Reproduce the actual refund immediately before it consumed the debit.
    await withWalletFork(l2RPC, blockNumber - 1n, await l2.getChainId(), async (rpc) => {
      const fork = createPublicClient({ transport: http(rpc) });
      await fork.simulateContract(call);
      await assert.rejects(
        fork.simulateContract({
          ...call,
          args: args.with(4, { ...args[4], account: activationAccount }),
        }),
        invalid,
      );

      const receiver = box.storageLayout.storage.find((entry) => entry.label === "receiver");
      const base = BigInt(receiver.slot);
      for (const [offset, value] of [
        [0n, toHex(BigInt(cfg.l1Hub), { size: 32 })],
        [1n, toHex(0, { size: 32 })],
      ]) {
        const stateDiff = [{ slot: toHex(base + offset, { size: 32 }), value }];
        await assert.rejects(
          fork.simulateContract({ ...call, stateOverride: [{ address: L2Outbox, stateDiff }] }),
          invalid,
        );
      }
    });
  }
  rows.push({
    step,
    originID,
    number: String(applied.blockNumber),
    blockHash: applied.blockHash,
    proxy: cfg.l1Dispatcher,
    codeHash: p.codeHash,
    storageRoot: p.storageHash,
  });
}
writeFileSync(file("receiver-bindings.json"), JSON.stringify(rows));
