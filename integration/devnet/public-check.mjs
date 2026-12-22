// Public submissions, archive discovery, and independent replay from Genesis.
import { freshNetworkFiles } from "../../tools/genesis/package.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { fromRlp, keccak256 } from "viem";
import { privateKeyToAccount } from "viem/accounts";
import { mkdirSync, copyFileSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  api,
  publicNodes,
  prepareFixture,
  start,
  stop,
  waitFor,
} from "../../tools/devnet/network.mjs";

const root = mkdtempSync(join(tmpdir(), "metis-public-"));
const get = (name, path) => api(root, name, path);
async function rpc(node, method, ...params) {
  const r = await api(root, node, "/", { jsonrpc: "2.0", id: 1, method, params });
  if (r.error) throw Error(r.error.message);
  return r.result;
}
const failures = [];
try {
  prepareFixture(root, "24950", true);
  assert.throws(() => prepareFixture(root, "24950", false), /devnet mode differs/);
  const signingNodes = ["validator", "sequencer-a", "sequencer-b"];
  const gateways = ["relay-a", "relay-b"];
  const { Archives } = JSON.parse(readFileSync(join(root, "full", "network.json"), "utf8"));
  for (const name of [...signingNodes, ...gateways]) {
    const path = join(root, name, "network.json");
    const cfg = JSON.parse(readFileSync(path, "utf8"));
    cfg.History = { ...cfg.History, Mode: "full", Witness: 1 };
    if (gateways.includes(name)) cfg.Archives = Archives;
    writeFileSync(path, JSON.stringify(cfg));
  }
  for (const name of [
    ...gateways,
    "archive",
    "archive-b",
    "sequencer-a",
    "sequencer-b",
    "validator",
  ])
    await start(root, name);
  await waitFor(
    async () =>
      (await get("archive", "/head")).H >= 2 && (await get("archive", "/public")).Mesh >= 2,
    "archive synchronization and gossip mesh",
  );
  const receipts = [];
  const originals = [];
  const signer = privateKeyToAccount("0x" + "3".padStart(64, "0"));
  for (const [nonce, size] of [
    [1, 0],
    [2, 130958],
  ]) {
    const raw = await signer.signTransaction({
      chainId: 761001,
      type: "eip1559",
      nonce,
      gas: nonce === 2 ? 9000000n : 5000000n,
      maxFeePerGas: 3000000000n,
      maxPriorityFeePerGas: 6n,
      value: 17n,
      to: "0x0000000000000000000000000000000000001234",
      data: "0x" + "00".repeat(size),
    });
    if (nonce === 2) assert.equal((raw.length - 2) / 2, 128 * 1024);
    const hash = await rpc("archive", "eth_sendRawTransaction", raw);
    assert.equal(hash, keccak256(raw));
    originals.push(Buffer.from(raw.slice(2), "hex"));
    const receipt = await waitFor(
      () => rpc("archive", "eth_getTransactionReceipt", hash),
      "public transaction " + hash,
    );
    assert.equal(receipt.status, "0x1");
    assert.equal(BigInt(receipt.daGasUsed), BigInt(size + 128));
    assert.equal(BigInt(receipt.daFee), BigInt(receipt.daGasUsed) * BigInt(receipt.daGasPrice));
    receipts.push(receipt);
  }
  const relays = await Promise.all(["relay-a", "relay-b"].map((n) => get(n, "/public")));
  assert(relays.some((r) => r.Push > 0));
  assert(relays.some((r) => r.LargePull > 0));
  assert(relays.some((r) => r.Announcements > 0));
  await stop(root, "relay-a");
  const height = (await get("archive", "/head")).H;
  const genesisOnly = join(root, "trusted-genesis");
  mkdirSync(genesisOnly);
  for (const file of freshNetworkFiles)
    copyFileSync(join(root, "source", file), join(genesisOnly, file));
  await start(root, "full", genesisOnly);
  await waitFor(async () => (await get("full", "/head")).H >= height, "fresh public Full");
  const expected = (await get("archive", "/archive/" + height)).Head;
  for (const name of ["full", "sequencer-a", "sequencer-b"]) {
    await waitFor(async () => (await get(name, "/head")).H >= height, name);
    assert.deepEqual((await get(name, "/committed/" + height)).Head, expected);
    for (const r of receipts)
      assert.deepEqual(await rpc(name, "eth_getTransactionReceipt", r.transactionHash), r);
  }
  const counts = originals.map(() => 0);
  const vault = JSON.parse(
    readFileSync("spec/protocol/v1.json"),
  ).SystemAddresses.L2OperationsVault.toLowerCase();
  let vaultBalance = 0n;
  const verifiedFees = new Set();
  for (let h = 1; h <= height; h++) {
    const block = await get("full", "/archive/" + h);
    assert.deepEqual(
      block.Head,
      (await get("archive", "/archive/" + h)).Head,
      "Common Head at H" + h,
    );
    const record = Buffer.from(block.Record, "base64");
    if (block.BAL) {
      const hex = (field) => "0x" + Buffer.from(block[field], "base64").toString("hex");
      const header = fromRlp(hex("Header"));
      assert.equal(keccak256(hex("BAL")), header[21]);
      const changes = fromRlp(hex("BAL")).find((account) => account[0] === vault)?.[3] ?? [];
      for (const [idx, value] of changes) {
        const balance = BigInt(value === "0x" ? "0" : value);
        const receipt = receipts.find(
          (r) =>
            r.blockHash === keccak256(hex("Header")) &&
            BigInt(r.transactionIndex) + 1n === BigInt(idx),
        );
        if (receipt) {
          assert.equal(balance - vaultBalance, BigInt(receipt.daFee));
          verifiedFees.add(receipt.transactionHash);
        }
        vaultBalance = balance;
      }
    }

    for (const [i, raw] of originals.entries()) {
      let pos = record.indexOf(raw);
      while (pos >= 0) {
        counts[i]++;
        pos = record.indexOf(raw, pos + raw.length);
      }
    }
  }
  assert.deepEqual(counts, [1, 1]);
  assert.equal(verifiedFees.size, 2);
  const active = await waitFor(async () => {
    const status = await get("full", "/public");
    return status.ActiveOpen > 0 && status.ActiveSelection > 0 && status;
  }, "Full verifies active Open and Selection before installation");
  assert.equal(active.LastActiveHeight, active.ObservedParent + 1);
  const replay = await get("full", "/public");
  assert.equal((await get("full", "/archive/2")).Head.E, 1);
  await start(root, "relay-a");
  await waitFor(async () => (await get("relay-a", "/head")).H >= height, "restored gateway");
  assert.deepEqual((await get("relay-a", "/committed/" + height)).Head, expected);
  await waitFor(
    async () => (await get("archive", "/public")).Headers > 0,
    "authenticated SignedHeader gossip",
  );
  function witnessEvicted(name, h) {
    return get(name, "/archive/" + h).then(
      () => false,
      (error) => {
        if (/returned HTTP 404/.test(error.message)) return true;
        throw error;
      },
    );
  }
  const retained = await get("archive", "/committed/1");
  for (const name of [...signingNodes, ...gateways]) {
    await waitFor(() => witnessEvicted(name, 1), name + " evicts the H1 state Witness");
    assert.equal((await get(name, "/committed/1")).Record, retained.Record);
  }
  const restoredParent = await get("validator", "/head");
  for (const name of publicNodes) {
    const status = await waitFor(() => {
      const sample = JSON.parse(
        execFileSync("build/metis-node", ["status", "--datadir", join(root, name)]),
      );
      if (name !== "validator") return sample;
      // Rejoining can change a progress claim between route preparation and Open.
      const check = sample.Production.FreshOpen;
      if (!check.Passed) {
        assert(check.Reason);
        return false;
      }
      return check.ParentH >= restoredParent.H && sample;
    }, name + " status after gateway rejoin");
    const core = signingNodes.includes(name);
    const config = JSON.parse(readFileSync(join(root, name, "network.json")));
    assert.equal(status.Role, config.Role, name);
    assert.equal(status.SyncMode, core ? "gateways" : "public", name);
    assert.equal(status.Slot, status.Head.H);
    assert.equal(Boolean(status.Production), core);
    assert.deepEqual(status.Head, (await get(name, "/committed/" + status.Slot)).Head);
    if (name === "validator") {
      const check = status.Production.FreshOpen;
      assert(check.Passed);
      assert.equal(check.Reason, "");
      assert(check.ParentH <= status.Head.H);
      assert.equal(
        check.ParentBlockID,
        (await get(name, "/committed/" + check.ParentH)).Head.BlockID,
      );
    }
    if (gateways.includes(name)) {
      assert.equal(status.Retention.Mode, "full");
      assert(status.Ranges.WitnessPrunedThrough >= 1);
    }
  }
  await stop(root, "sequencer-a");
  await stop(root, "sequencer-b");
  await stop(root, "validator");
  await start(root, "validator");
  const beforeRestart = await get("validator", "/head");
  // Only the restarted Sequencer can supply a bid and Reveal for a NORMAL result.
  await start(root, "sequencer-a");
  const freshTransaction = await signer.signTransaction({
    chainId: 761001,
    type: "eip1559",
    nonce: 3,
    gas: 21000n,
    maxFeePerGas: 3000000000n,
    maxPriorityFeePerGas: 6n,
    value: 23n,
    to: "0x0000000000000000000000000000000000001234",
  });
  const freshHash = await rpc("archive", "eth_sendRawTransaction", freshTransaction);
  assert.equal(freshHash, keccak256(freshTransaction));
  const freshReceipt = await waitFor(
    () => rpc("archive", "eth_getTransactionReceipt", freshHash),
    "new transaction signed and revealed after Validator and Sequencer restart",
  );
  assert.equal(freshReceipt.status, "0x1");
  assert(BigInt(freshReceipt.blockNumber) > BigInt(beforeRestart.E));
  await waitFor(
    async () => (await get("validator", "/head")).E >= Number(freshReceipt.blockNumber),
    "Validator installs the new NORMAL result",
  );
  await waitFor(
    () => witnessEvicted("validator", beforeRestart.H),
    "Witness eviction advances again after restart",
  );
  console.log(
    JSON.stringify({
      height,
      transactions: receipts.map((r) => r.transactionHash),
      postRestartTransaction: freshHash,
      historyMatchesArchive: true,
      firstSourceThrough: replay.FirstSourceThrough,
    }),
  );
} catch (error) {
  failures.push(error);
}
const cleanup = await Promise.allSettled(publicNodes.map((n) => stop(root, n)));
for (const result of cleanup) {
  if (result.status === "rejected") failures.push(result.reason);
}
if (failures.length)
  throw new AggregateError(failures, "Public devnet acceptance failed. Evidence: " + root);
rmSync(root, { recursive: true, force: true });
