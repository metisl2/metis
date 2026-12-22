// Reproduce the five-process core devnet acceptance from an empty network root.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  copyFileSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { parseArgs } from "node:util";
import {
  api,
  exportHistory,
  nodes,
  prepareFixture,
  start,
  stop,
  waitFor,
} from "../../tools/devnet/network.mjs";

async function run(root, port) {
  const head = (name) => api(root, name, "/head");
  const archivedHead = async (name, h) => (await api(root, name, "/archive/" + h)).Head;
  async function rpc(name, method, ...params) {
    const reply = await api(root, name, "/", { jsonrpc: "2.0", id: 1, method, params });
    if (reply.error) throw Error(reply.error.message);
    return reply.result;
  }

  prepareFixture(root, port);
  assert.throws(() => prepareFixture(root, port, true), /devnet mode differs/);
  // A uses adaptive pricing. B bids zero for empty blocks and 2 Gwei for the
  // transaction below. Both must agree on the signed settlement.
  const configPath = join(root, "sequencer-b", "network.json");
  const config = JSON.parse(readFileSync(configPath, "utf8"));
  config.sequencer = { bid: { mode: "fixed", fixed: { empty_gwei: 0, funded_gwei: 2 } } };
  writeFileSync(configPath, JSON.stringify(config));
  const archive = join(root, "export");
  const failures = [];
  let height, receipt;
  try {
    for (const name of ["relay-a", "relay-b", "sequencer-b"]) await start(root, name);
    await waitFor(async () => (await head("sequencer-b")).H === 0, "genesis");
    await assert.rejects(exportHistory(root, "sequencer-b", 1, archive), /HTTP 404/);
    assert.equal(existsSync(archive), false);
    // A PID from another member using the same executable and subcommand is stale here.
    const sequencerPID = await api(root, "sequencer-b", "/ready");
    const otherPIDFile = join(root, "sequencer-a", "pid");
    copyFileSync(join(root, "sequencer-b", "pid"), otherPIDFile);
    await stop(root, "sequencer-a");
    assert.equal(existsSync(otherPIDFile), false);
    assert.equal(await api(root, "sequencer-b", "/ready"), sequencerPID);
    // The first sequencer owns its admin port. A new process must report
    // its own bind failure even while the original serves healthy responses.
    const other = join(root, "port-conflict");
    prepareFixture(other, port);
    try {
      await assert.rejects(start(other, "sequencer-b"), /exited before startup/);
      assert.equal(existsSync(join(other, "sequencer-b", "pid")), false);
    } finally {
      await stop(other, "sequencer-b");
      rmSync(other, { recursive: true, force: true });
    }
    await stop(root, "sequencer-b");
    for (const name of ["sequencer-a", "validator"]) await start(root, name);
    await waitFor(async () => (await head("relay-b")).H >= 3, "first live NORMAL");
    await stop(root, "relay-a");
    await start(root, "sequencer-b");
    await waitFor(async () => (await head("sequencer-b")).H >= 3, "continuous catch-up");
    for (const h of [1, 2])
      assert.equal((await archivedHead("sequencer-b", h)).E, 1, "CL-only height");

    const raw = execFileSync(
      "cast",
      [
        "mktx",
        "0x0000000000000000000000000000000000001234",
        "--value",
        "17",
        "--gas-limit",
        "500000",
        "--gas-price",
        "3000000000",
        "--priority-gas-price",
        "6",
        "--nonce",
        "1",
        "--chain",
        "761001",
        "--private-key",
        "3".padStart(64, "0"),
      ],
      { encoding: "utf8" },
    ).trim();
    const estimate = await rpc(
      "sequencer-b",
      "metis_estimateTransactionFees",
      "0x6813Eb9362372EEF6200f3b1dbC3f819671cBA69",
      raw,
    );
    const bidBalance = async () =>
      BigInt((await rpc("sequencer-b", "metis_getSequencer", "0x1")).bidBalanceGwei);
    // B can relay a transaction to A while it is still catching up over
    // the remaining gateway. Wait for both bids in the same auction.
    const { AdminPort } = JSON.parse(readFileSync(join(root, "validator", "network.json"), "utf8"));
    await waitFor(async () => {
      const response = await fetch("http://127.0.0.1:" + AdminPort + "/metrics");
      const metrics = (await response.text()).split("\n");
      return metrics.includes('metis_auction_bid_work{stage="frozen"} 2');
    }, "both Sequencers bidding through relay B");
    const before = await bidBalance();
    const tx = await rpc("sequencer-b", "eth_sendRawTransaction", raw);
    const readReceipt = (name) => rpc(name, "eth_getTransactionReceipt", tx);
    receipt = await waitFor(() => readReceipt("sequencer-b"), "committed receipt");
    assert.equal(receipt.status, "0x1");
    assert.equal(before - (await bidBalance()), 2n, "fixed bid settles exactly once");
    assert.equal(BigInt(receipt.daGasUsed), 128n);
    assert.equal(receipt.daFee, estimate.daFee);
    assert.equal(
      BigInt(receipt.totalNetworkFee),
      BigInt(receipt.daFee) + BigInt(receipt.gasUsed) * BigInt(receipt.effectiveGasPrice),
    );
    assert.deepEqual(
      await waitFor(() => readReceipt("sequencer-a"), "replicated receipt"),
      receipt,
    );

    // Keep the fifteen-height prefix and include the transfer even if B
    // joined later. Rust independently checks its inclusion and winner.
    height = Math.max(15, (await head("sequencer-b")).H);
    await start(root, "relay-a");
    for (const name of nodes) await waitFor(async () => (await head(name)).H >= height, name);
    for (let h = 1; h <= height; h++) {
      const expected = await archivedHead("validator", h);
      for (const name of nodes)
        assert.deepEqual(await archivedHead(name, h), expected, name + " at H=" + h);
    }
    await exportHistory(root, "sequencer-b", height, archive);
  } catch (error) {
    failures.push(error);
  }
  const results = await Promise.allSettled(nodes.map((name) => stop(root, name)));
  for (const result of results) {
    if (result.status === "rejected") failures.push(result.reason);
  }
  if (failures.length === 1) throw failures[0];
  if (failures.length > 1) throw new AggregateError(failures, "Multiple devnet check failures");

  execFileSync(
    "go",
    [
      "run",
      "./cmd/metis-node",
      "replay",
      "signed",
      "--records",
      archive,
      "--network",
      archive,
      "--datadir",
      join(root, "offline"),
      "--through",
      String(height),
      "--expected-head",
      join(archive, "head.json"),
    ],
    { stdio: "inherit" },
  );
  execFileSync(
    "cargo",
    [
      "test",
      "--locked",
      "-p",
      "metis-protocol",
      "--test",
      "consensus",
      "distributed_history",
      "--",
      "--ignored",
    ],
    { stdio: "inherit", env: { ...process.env, METIS_REPLAY_HISTORY_DIR: archive } },
  );
  const fields = ["transactionHash", "daGasUsed", "daGasPrice", "daFee", "totalNetworkFee"];
  console.log(JSON.stringify(receipt, fields));
}

const { values } = parseArgs({
  options: {
    dir: { type: "string" },
    "base-port": { type: "string", default: "24800" },
    help: { type: "boolean", short: "h" },
  },
});
if (values.help) {
  console.log("node integration/devnet/check.mjs [--dir NEW_DIRECTORY] [--base-port PORT]");
} else if (values.dir) {
  const root = resolve(values.dir);
  mkdirSync(dirname(root), { recursive: true });
  mkdirSync(root);
  await run(root, values["base-port"]);
} else {
  const root = mkdtempSync(join(tmpdir(), "metis-devnet-"));
  try {
    await run(root, values["base-port"]);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
}
