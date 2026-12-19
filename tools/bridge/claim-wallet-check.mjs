// Replay wallet actions on an isolated EVM fork of the signed Metis Earn block.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { withWalletFork } from "./wallet-fork.mjs";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  encodeFunctionData,
  getAddress,
  http,
  parseEther,
  toHex,
  zeroAddress,
} from "viem";
import { privateKeyToAccount, generatePrivateKey } from "viem/accounts";
const [work, archive] = process.argv.slice(2);
const load = (p) => JSON.parse(readFileSync(p));
const m = load(join(work, "source/manifest.json")),
  system = load("spec/protocol/v1.json").SystemAddresses;
const earn = load(join(work, "deliver-l2.receipts.json"))[0].Receipt;
const block = BigInt(earn.blockNumber);
await withWalletFork(archive, block, m.ChainID, async (rpc) => {
  const chain = defineChain({
    id: m.ChainID,
    name: "Fee wallet fork",
    nativeCurrency: { name: "METIS", symbol: "METIS", decimals: 18 },
    rpcUrls: { default: { http: [rpc] } },
  });
  const client = createPublicClient({ chain, transport: http(rpc) });
  const wallet = (account) => createWalletClient({ chain, account, transport: http(rpc) });
  const key = (i) => privateKeyToAccount(toHex(i, { size: 32 }));
  const owner = wallet(key(8)),
    operator = wallet(key(9)),
    operationsVaultOwner = wallet(key(6)),
    liquid = wallet(key(3)),
    next = wallet(privateKeyToAccount(generatePrivateKey()));
  assert.equal(owner.account.address, getAddress(m.FeeLedgerOwner));
  assert.equal(operationsVaultOwner.account.address, getAddress(m.OperationsVaultOwner));
  const art = (n) => load("contracts/out/" + n + ".sol/" + n + ".json").abi;
  const ledger = system.L2FeeLedger,
    eth = system.L2ETH;
  const get = (n, address, functionName, args = []) =>
    client.readContract({ abi: art(n), address, functionName, args });
  const call = (n, to, functionName, args) => ({
    to,
    data: encodeFunctionData({ abi: art(n), functionName, args }),
    value: 0n,
  });
  const pay = async (sender, tx, expected = "success") => {
    const h = await sender.sendTransaction({
      to: tx.to,
      value: BigInt(tx.value),
      data: tx.data ?? "0x",
      gas: 400000n,
    });
    const r = await client.waitForTransactionReceipt({ hash: h, pollingInterval: 100 });
    assert.equal(r.status, expected);
    return r;
  };
  const quote = (anchor, to, amount) =>
    JSON.parse(
      execFileSync(
        "node",
        [
          "tools/bridge/prepare-claim.mjs",
          rpc,
          anchor,
          to,
          ...(amount === undefined ? [] : [String(amount)]),
        ],
        { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] },
      ),
    );
  const debt = () => get("L2FeeLedger", ledger, "claimableETHWei");
  const balance = (who) => get("L2BridgeETH", eth, "balanceOf", [who]);
  const earned = await debt();
  assert(earned > 1n);
  assert.equal((await client.getBlock({ blockNumber: block })).hash, earn.blockHash);
  const half = earned / 2n;
  const partial = quote(earn.blockHash, owner.account.address, half);
  assert.equal(partial.from, owner.account.address);
  assert.throws(() => quote(earn.blockHash, zeroAddress, 1n), /invalid claim recipient/);
  assert.throws(() => quote(earn.blockHash, next.account.address, 0n), /unavailable fee claim/);
  assert.throws(
    () => quote(earn.blockHash, next.account.address, earned + 1n),
    /unavailable fee claim/,
  );
  for (const signer of [next, operationsVaultOwner])
    await pay(liquid, { to: signer.account.address, value: parseEther("0.02") });
  const operationsVault = system.L2OperationsVault;
  const outbox = system.L2Outbox;
  const pause = call("L2Outbox", outbox, "pauseSending", [true]);
  await pay(operationsVaultOwner, pause, "reverted");
  const args = [operator.account.address, "0x", 10000n];
  const [domain, price, version] = await get("L2Outbox", outbox, "quoteGenericFee", args);
  const send = call("L2Outbox", outbox, "sendGeneric", [...args, domain, version]);
  send.value = price;
  await client.call({ account: liquid.account.address, ...send, gas: 400000n });
  await pay(liquid, pause);
  const before = await client.getBalance({ address: operationsVault });
  const blocked = await pay(liquid, send, "reverted");
  assert.equal(blocked.logs.length, 0);
  assert.equal(await client.getBalance({ address: operationsVault }), before);
  await pay(
    operationsVaultOwner,
    call("L2OperationsVault", operationsVault, "transferOwnership", [liquid.account.address]),
  );
  await pay(liquid, call("L2OperationsVault", operationsVault, "acceptOwnership", []));
  const pull = call("L2OperationsVault", operationsVault, "withdraw", [
    operator.account.address,
    1n,
  ]);
  await pay(operationsVaultOwner, pull, "reverted");
  assert.equal(await client.getBalance({ address: operationsVault }), before);
  const withdrawal = await pay(liquid, pull);
  assert.equal(await client.getBalance({ address: operationsVault }), before - 1n);
  await pay(liquid, partial, "reverted");
  assert.equal(await debt(), earned);
  const oldBalance = await balance(owner.account.address),
    newBalance = await balance(next.account.address);
  const first = await pay(owner, partial);
  assert.equal(await debt(), earned - half);
  const stale = quote("latest", next.account.address);
  await pay(owner, call("L2FeeLedger", ledger, "transferOwnership", [next.account.address]));
  assert.equal(quote("latest", next.account.address).from, owner.account.address);
  const accepted = await pay(next, call("L2FeeLedger", ledger, "acceptOwnership", []));
  const denied = await pay(owner, stale, "reverted");
  const workerDenied = await pay(operator, stale, "reverted");
  assert.equal(await debt(), earned - half);
  const current = quote("latest", next.account.address);
  assert.equal(current.from, next.account.address);
  assert.equal(quote(earn.blockHash, owner.account.address, half).from, owner.account.address);
  const last = await pay(next, current);
  assert.equal(await debt(), 0n);
  assert.equal((await balance(owner.account.address)) - oldBalance, half);
  assert.equal((await balance(next.account.address)) - newBalance, earned - half);
  assert.throws(() => quote("latest", next.account.address), /unavailable fee claim/);
  const duplicate = await pay(next, current, "reverted");
  writeFileSync(
    join(work, "claim-wallet-result.json"),
    JSON.stringify({
      earn: earn.transactionHash,
      block: earn.blockHash,
      earned: String(earned),
      partial: String(half),
      remaining: String(earned - half),
      partialClaim: first.transactionHash,
      ownershipAccepted: accepted.transactionHash,
      vaultWithdrawal: withdrawal.transactionHash,
      staleOwner: denied.transactionHash,
      workerDenied: workerDenied.transactionHash,
      finalClaim: last.transactionHash,
      duplicate: duplicate.transactionHash,
    }),
  );
});
