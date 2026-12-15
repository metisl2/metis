// Reproducible response-boundary load on the first dedicated relay.
import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import { once } from "node:events";
import {
  closeSync,
  existsSync,
  mkdtempSync,
  openSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { privateKeyToAccount } from "viem/accounts";
import {
  api,
  prepareFixture,
  start,
  stop,
  waitFor,
  exportHistory,
} from "../../tools/devnet/network.mjs";

const root = mkdtempSync(join(tmpdir(), "metis-background-"));
const children = [];
const ordinary = ["relay-b", "validator", "archive", "archive-b", "full"];
const failures = [];
const account = privateKeyToAccount("0x" + "3".padStart(64, "0"));
async function rpc(node, method, ...params) {
  const response = await api(root, node, "/", { jsonrpc: "2.0", id: 1, method, params });
  if (response.error) throw Error(method + " " + response.error.message);
  return response.result;
}
async function submitPrefix(winner) {
  const nonce = Number(
    BigInt(await rpc("full", "eth_getTransactionCount", account.address, "latest")),
  );
  const hashes = [];
  for (let i = 0; i < 2; i++) {
    const raw = await account.signTransaction({
      chainId: 761001,
      type: "eip1559",
      nonce: nonce + i,
      gas: 21000n,
      maxFeePerGas: 4000000000n,
      maxPriorityFeePerGas: 10n,
      value: 1n,
      to: account.address,
    });
    hashes.push(await rpc("full", "eth_sendRawTransaction", raw));
  }
  await waitFor(async () => {
    const txs = await Promise.all(
      hashes.map((hash) => rpc(winner, "eth_getTransactionByHash", hash)),
    );
    return (
      txs.every((tx, i) => tx?.hash === hashes[i] && BigInt(tx.nonce) === BigInt(nonce + i)) &&
      BigInt(await rpc(winner, "eth_getTransactionCount", account.address, "pending")) ===
        BigInt(nonce + 2)
    );
  }, "winner received consecutive transactions");
  return hashes;
}
function fixture(name, test) {
  const dir = join(root, name);
  const log = openSync(join(dir, "node.log"), "a");
  try {
    const child = spawn(
      "build/metis-auction-peer",
      ["-test.run=^" + test + "$", "-auction-peer-dir", dir],
      {
        stdio: ["ignore", log, log],
      },
    );
    children.push({ child, exit: once(child, "exit"), name });
  } finally {
    closeSync(log);
  }
}
try {
  prepareFixture(root, process.env.METIS_BACKGROUND_BASE_PORT ?? "25150", true);
  writeFileSync(join(root, "load-profile"), "");
  fixture("relay-a", "TestLoadedGateway");
  for (const name of ["sequencer-a", "sequencer-b"]) fixture(name, "TestAuctionPeer");
  for (const name of ordinary.slice(0, -1)) await start(root, name);
  for (const n of ["relay-a", "relay-b", "sequencer-a", "sequencer-b", "archive", "archive-b"])
    await waitFor(async () => (await api(root, n, "/head")).H === 2, n + " installed parent");
  await stop(root, "relay-b");
  const tx = await account.signTransaction({
    chainId: 761001,
    type: "eip1559",
    nonce: 1,
    gas: 5000000n,
    maxFeePerGas: 3000000000n,
    maxPriorityFeePerGas: 6n,
    value: 17n,
    to: "0x0000000000000000000000000000000000001234",
  });
  writeFileSync(join(root, "load-tx"), tx.slice(2));
  await waitFor(() => {
    if (children.some((p) => p.child.exitCode !== null)) throw Error("fixture exited");
    return existsSync(join(root, "load-result"));
  }, "saturated auction and completed background requests");
  const usage = JSON.parse(readFileSync(join(root, "load-result"), "utf8"));
  assert.equal(usage.PeakStreams, usage.StreamLimit);
  assert(
    usage.PeakBytes <= usage.ByteLimit &&
      usage.PeakConnections <= usage.ConnectionLimit &&
      usage.Rejected > 0,
  );
  const gatewayPort = JSON.parse(readFileSync(join(root, "relay-a", "network.json"))).AdminPort;
  const gatewayMetrics = await (await fetch("http://127.0.0.1:" + gatewayPort + "/metrics")).text();
  assert.ok(gatewayMetrics.includes('metis_node_info{role="gateway"} 1'));
  const rejected = gatewayMetrics.match(/^metis_background_rejections_total (.+)$/m);
  assert.ok(rejected && Number(rejected[1]) >= usage.Rejected);
  await start(root, "relay-b");
  await start(root, "full");
  await waitFor(async () => (await api(root, "full", "/head")).H === 3, "Full catch-up after load");
  const target = await api(root, "relay-a", "/head");
  assert.deepEqual(await api(root, "full", "/head"), target);
  // Only relay B can reach the H4 winner. The H3 and H5 windows have only relay A.
  const prior = children.find((p) => p.name === "sequencer-a");
  prior.child.kill("SIGTERM");
  assert.deepEqual(await prior.exit, [0, null]);
  const path = join(root, "sequencer-a", "network.json");
  const config = JSON.parse(readFileSync(path));
  const [relayA, relayB] = config.Gateways;
  // Fault only this peer's route to A. B cannot authenticate as A at B's endpoint.
  config.Gateways[0] = relayB.split("/p2p/")[0] + "/p2p/" + relayA.split("/p2p/")[1];
  writeFileSync(path, JSON.stringify(config));
  fixture("sequencer-a", "TestAuctionPeer");
  await waitFor(
    async () => (await api(root, "sequencer-a", "/head")).H === 3,
    "winner resumes via relay B",
  );
  const firstBatch = await submitPrefix("sequencer-a");
  writeFileSync(join(root, "allow-4"), "");
  await waitFor(
    async () => (await api(root, "full", "/head")).H === 4,
    "Full tracks sustained load",
  );
  const prefix = await api(root, "full", "/head");
  const secondBatch = await submitPrefix("sequencer-b");
  await stop(root, "full");
  await stop(root, "archive");
  await stop(root, "relay-b");
  writeFileSync(join(root, "allow-5"), "");
  await waitFor(
    () => existsSync(join(root, "sustained-result")),
    "single relay NORMAL during Full outage",
  );
  const sustained = JSON.parse(readFileSync(join(root, "sustained-result"), "utf8"));
  assert.ok(sustained.Completed > 0 && sustained.Rejected > 0);
  await waitFor(
    async () => (await api(root, "archive-b", "/head")).H === 5,
    "surviving archive has the missing block",
  );
  await start(root, "full");
  await waitFor(
    async () => (await api(root, "full", "/head")).H === 5,
    "Full resumes with first archive offline",
  );
  const restored = await api(root, "full", "/head");
  assert.deepEqual((await api(root, "full", "/archive/4")).Head, prefix);
  await waitFor(
    async () => (await api(root, "archive-b", "/head")).H === 5,
    "second archive reaches restored Full",
  );
  assert.deepEqual(restored, await api(root, "archive-b", "/head"));
  assert.deepEqual(restored, await api(root, "relay-a", "/head"));
  for (const [height, hashes] of [
    [4, firstBatch],
    [5, secondBatch],
  ]) {
    const block = (await api(root, "archive-b", "/archive/" + height)).Head;
    for (const hash of hashes) {
      const receipt = await rpc("full", "eth_getTransactionReceipt", hash);
      assert.equal(receipt?.blockHash, block.ExecutionHash);
      assert.equal(receipt.status, "0x1");
    }
  }
  for (let h = 1; h <= restored.H; h++) {
    const archived = await api(root, "archive-b", "/archive/" + h);
    assert.deepEqual(await api(root, "full", "/archive/" + h), archived);
    assert.deepEqual(await rpc("full", "metis_getCommonHead", "0x" + h.toString(16)), {
      ...archived.Head,
      height: "0x" + h.toString(16),
    });
  }
  assert.equal(
    await rpc("full", "eth_getTransactionCount", account.address, "pending"),
    await rpc("full", "eth_getTransactionCount", account.address, "latest"),
  );
  const archiveStatus = await api(root, "archive-b", "/public");
  assert.equal((await api(root, "full", "/public")).HistoryPeer, archiveStatus.ID);
  const status = await api(root, "full", "/status");
  assert.deepEqual(status.L1Source, (await api(root, "archive-b", "/status")).L1Source);
  const port = JSON.parse(readFileSync(join(root, "full", "network.json"))).AdminPort;
  const metrics = (await (await fetch("http://127.0.0.1:" + port + "/metrics")).text()).split("\n");
  for (const [name, value] of Object.entries({
    metis_consensus_height: restored.H,
    metis_slot_number: status.Slot,
    metis_execution_height: restored.E,
    metis_l1_published_slot: status.L1Source.BeaconSlot,
  })) {
    assert.ok(metrics.includes(name + " " + value));
  }
  await exportHistory(root, "full", 5, join(root, "export"));
  await assert.rejects(api(root, "full", "/prune/1/1", {}), /503/);
  await start(root, "archive");
  await waitFor(
    async () => (await api(root, "archive", "/head")).H === 5,
    "both archives restored",
  );
  const pruned = await api(root, "full", "/prune/1/1", {});
  assert.equal(new Set(pruned.Archives).size, 2);
  await assert.rejects(api(root, "full", "/archive/1"), /404/);
  assert.deepEqual((await api(root, "full", "/archive/4")).Head, prefix);
  await stop(root, "validator");
  execFileSync("go", ["test", "./node", "-count=1", "-v", "-run", "^TestLoadedAuctionReceipts$"], {
    stdio: "inherit",
    env: { ...process.env, METIS_LOAD_ARCHIVE: root },
  });
  console.log(JSON.stringify({ saturatedHeight: 3, usage, sustained, prefix, head: restored }));
} catch (error) {
  failures.push(error);
}
for (const p of children) p.child.kill("SIGTERM");
for (const result of await Promise.allSettled([
  ...children.map(async (p) => {
    const [code] = await p.exit;
    if (code !== 0) {
      const log = readFileSync(join(root, p.name, "node.log"), "utf8");
      throw Error(
        p.name + " exited " + code + "\n" + log.trimEnd().split("\n").slice(-12).join("\n"),
      );
    }
  }),
  ...ordinary.map((n) => stop(root, n)),
]))
  if (result.status === "rejected") failures.push(result.reason);
if (failures.length) throw new AggregateError(failures, "background acceptance failed: " + root);
rmSync(root, { recursive: true, force: true });
