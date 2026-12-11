// Independent nodes use a fixed signed history so every recovered head has an offline oracle.
import { freshNetworkFiles } from "../../tools/genesis/package.mjs";
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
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
import { join, resolve } from "node:path";
import {
  api,
  exportHistory,
  prepareFixture,
  stop as stopDevnet,
  waitFor,
} from "../../tools/devnet/network.mjs";

const root = mkdtempSync(join(tmpdir(), "metis-node-"));
const binary = resolve("build/metis-node");
const fixture = join(root, "source");
const trusted = join(root, "trusted");
const basePort = Number(process.env.METIS_RECOVERY_BASE_PORT ?? 25100);
const nodes = new Map();
const read = (path) => JSON.parse(readFileSync(path));
const command = (name, action, ...args) =>
  execFileSync(binary, [...action.split(" "), "--datadir", join(root, name), ...args], {
    encoding: "utf8",
    stdio: ["ignore", "pipe", "pipe"],
  });
const status = (name) => JSON.parse(command(name, "status"));
async function startArchive(name, index, ...network) {
  const address = "/ip4/127.0.0.1/udp/" + (basePort + index) + "/quic-v1";
  await start(
    name,
    "--history.mode",
    "archive",
    "--listen",
    address,
    "--announce",
    address,
    "--admin-port",
    String(basePort + 10 + index),
    "--network",
    trusted,
    ...network,
  );
  const id = status(name).PeerID;
  return { id, address: address + "/p2p/" + id };
}
function replay(dir, source, count, ...args) {
  execFileSync(
    "go",
    [
      "run",
      "./cmd/metis-node",
      "replay",
      "signed",
      "--datadir",
      dir,
      "--records",
      source,
      "--network",
      trusted,
      "--through",
      String(count),
      ...args,
    ],
    { stdio: "inherit" },
  );
}
async function start(name, ...args) {
  const child = spawn(binary, ["run", "--datadir", join(root, name), ...args], {
    cwd: root,
    stdio: ["ignore", "ignore", "inherit"],
  });
  const exit = once(child, "exit");
  nodes.set(name, { child, exit });
  await waitFor(async () => {
    if (child.exitCode !== null || child.signalCode) throw Error(name + " exited during startup");
    return (
      existsSync(join(root, name, "network.json")) &&
      (await api(root, name, "/ready")) === child.pid
    );
  }, name + " startup");
}
async function stop(name, signal = "SIGTERM") {
  const proc = nodes.get(name);
  if (!proc) return;
  proc.child.kill(signal);
  await proc.exit;
  nodes.delete(name);
}
try {
  mkdirSync(fixture);
  mkdirSync(trusted);
  execFileSync("tar", ["-xzf", "spec/testvectors/distributed-history.tar.gz", "-C", fixture]);
  for (const f of freshNetworkFiles(fixture)) copyFileSync(join(fixture, f), join(trusted, f));
  const expected = read(join(fixture, "head.json"));
  const seed = await startArchive("seed", 1);
  const first = await startArchive("first", 0, "--seed", seed.address);
  await stop("first");
  const fallback = await startArchive("fallback", 2);
  await stop("fallback");
  const second = await startArchive("second", 3, "--seed", seed.address);
  await stop("second");
  const initialization = join(root, "full.json");
  const fullAddress = `/ip4/127.0.0.1/udp/${basePort + 4}/quic-v1`;
  const fullAdminPort = basePort + 14;
  writeFileSync(
    initialization,
    JSON.stringify({
      Dir: join(root, "full"),
      Network: trusted,
      Listen: fullAddress,
      Announce: fullAddress,
      AdminPort: fullAdminPort,
      RPC: { HTTP: true, HTTPAddr: "127.0.0.1", HTTPPort: basePort + 24 },
      Seeds: [seed.address, fallback.address],
      Archives: [first.id, second.id],
    }),
  );
  // Only the two history providers receive offline records. Full has Genesis materials alone.
  replay(join(root, "second"), fixture, 2, "--resume");
  replay(
    join(root, "fallback"),
    fixture,
    expected.H,
    "--resume",
    "--expected-head",
    join(fixture, "head.json"),
  );
  await start("second");
  await waitFor(
    async () => (await api(root, "seed", "/head")).H === 2,
    "bootstrap peer sees second archive",
  );
  await start("full", "--config", initialization);
  const fullID = status("full").PeerID;
  assert.throws(() => prepareFixture(root, undefined, false), /standalone node configuration/);
  await waitFor(async () => status("full").Head.H === 2, "cold replay via second archive");
  assert.equal((await api(root, "full", "/public")).FirstSource, second.id);
  await assert.rejects(
    api(root, "full", "/node/" + second.id + "/", {
      jsonrpc: "2.0",
      id: 1,
      method: "eth_blockNumber",
      params: [],
    }),
    /HTTP 404/,
  );
  const prefix = status("full").Head;
  for (let h = 1; h <= 2; h++)
    assert.deepEqual(
      (await api(root, "full", "/archive/" + h)).Head,
      (await api(root, "second", "/archive/" + h)).Head,
    );
  assert.throws(
    () => command("second", "history prune-witnesses", "--from", "1", "--to", "1"),
    /404/,
  );
  // A standalone node uses the same executable but must not be stopped as a devnet member.
  writeFileSync(join(root, "full", "pid"), String(nodes.get("full").child.pid));
  await stopDevnet(root, "full");
  assert.equal(status("full").PeerID, fullID);
  await stop("full", "SIGKILL");
  rmSync(initialization);
  assert.throws(
    () => command("full", "run", "--history.mode", "archive"),
    /startup configuration differs from saved/,
  );
  await start("full");
  await waitFor(
    async () => status("full").State === "waiting_header",
    "restarted node reaches its existing head",
  );
  await stop("second");
  await stop("seed");
  await waitFor(async () => {
    const s = status("full");
    return s.State === "waiting_source" && s.Source && s.Reason;
  }, "loss of all sources while Full stays online");
  assert.deepEqual(status("full").Head, prefix);
  assert.equal(status("full").PeerID, fullID);
  await start("fallback");
  await waitFor(async () => status("full").Head.H === expected.H, "resume from public source");
  assert.equal((await api(root, "full", "/public")).HistoryPeer, fallback.id);
  assert.deepEqual(status("full").Head, expected);
  const batch = await api(root, "full", "/", [
    { jsonrpc: "2.0", id: 1, method: "eth_blockNumber", params: [] },
    { jsonrpc: "2.0", id: 2, method: "private_arbitrary_method", params: [] },
  ]);
  assert.equal(BigInt(batch[0].result), BigInt(expected.E));
  assert.equal(batch[1].error.code, -32601);
  const recovered = status("full");
  assert.equal(recovered.Slot, expected.H);
  const metrics = await (
    await fetch("http://127.0.0.1:" + fullAdminPort + "/node/" + fullID + "/metrics")
  ).text();
  assert.equal(metrics, metrics.replaceAll("private_arbitrary_method", ""));
  assert.match(metrics, /^metis_node_info\{role="observer"\} 1$/m);
  assert.match(
    metrics,
    /^metis_rpc_calls_total\{method_group="other",result="method_not_found"\} 1$/m,
  );
  assert.match(metrics, /^metis_rpc_http_request_duration_seconds_count\{status_class="2xx"\} 1$/m);
  assert.doesNotMatch(metrics, /stage="replay_verify"/);
  for (const stage of ["replay_local", "install"]) {
    const series = `metis_sync_stage_duration_seconds_count{result="ok",stage="${stage}"}`;
    assert.equal(
      Number(
        metrics
          .split("\n")
          .find((line) => line.startsWith(series + " "))
          ?.split(" ")[1],
      ),
      expected.H - prefix.H,
      stage,
    );
  }
  for (const [name, value] of Object.entries({
    metis_sync_remote_consensus_height: expected.H,
    metis_safety_halted: 0,
    metis_consensus_height: expected.H,
    metis_slot_number: expected.H,
    metis_execution_height: expected.E,
    metis_l1_published_timestamp_seconds: recovered.L1Source.ExecutionTime,
    metis_l1_published_slot: recovered.L1Source.BeaconSlot,
    metis_l1_lag_at_common_head_seconds: Math.max(
      0,
      expected.Time - recovered.L1Source.ExecutionTime,
    ),
  }))
    assert.equal(
      Number(
        metrics
          .split("\n")
          .find((line) => line.startsWith(name + " "))
          ?.split(" ")[1],
      ),
      value,
      name,
    );

  assert.throws(
    () => command("full", "history prune-witnesses", "--from", "1", "--to", "1"),
    /503/,
  );
  for (let h = 1; h <= expected.H; h++)
    assert.deepEqual(
      (await api(root, "full", "/archive/" + h)).Head,
      (await api(root, "fallback", "/archive/" + h)).Head,
    );
  await start("second");
  assert.deepEqual((await api(root, "second", "/archive/2")).Head, prefix);
  const exported = join(root, "exported");
  await exportHistory(root, "full", expected.H, exported);
  await start("seed");
  await start("first");
  await waitFor(async () => status("first").Head.H >= 2, "first archive joins");
  const receipt = await waitFor(async () => {
    try {
      return JSON.parse(command("full", "history prune-witnesses", "--from", "1", "--to", "1"));
    } catch (error) {
      if (!error.stderr?.includes("503 Service Unavailable")) throw error;
    }
  }, "two routed archives verify retained prefix");
  assert.deepEqual(receipt.Archives, [first.id, second.id]);
  assert.deepEqual(receipt.Head, (await api(root, "second", "/archive/1")).Head);
  await assert.rejects(api(root, "full", "/archive/1"), /404/);
  assert.deepEqual((await api(root, "full", "/archive/2")).Head, prefix);

  await waitFor(
    async () =>
      status("first").Head.H >= expected.H - 2 && status("second").Head.H >= expected.H - 2,
    "both Archives cover the automatic window",
  );
  await stop("full", "SIGKILL");
  const configPath = join(root, "full", "network.json");
  const config = read(configPath);
  writeFileSync(configPath, JSON.stringify({ ...config, History: { Witness: 2 } }));
  await start("full");
  await waitFor(
    async () => status("full").Ranges.WitnessPrunedThrough === expected.H - 2,
    "automatic Witness cleanup after restart",
  );
  await assert.rejects(api(root, "full", "/archive/" + (expected.H - 2)), /404/);
  assert.deepEqual((await api(root, "full", "/archive/" + expected.H)).Head, expected);
  assert.equal((await api(root, "full", "/committed/1")).Head.H, 1);
  await stop("full", "SIGKILL");
  await stop("first");
  await stop("second");
  await start("full");
  assert.deepEqual(status("full").Head, expected);
  assert.equal(status("full").Ranges.WitnessPrunedThrough, expected.H - 2);
  await assert.rejects(api(root, "full", "/archive/" + (expected.H - 2)), /404/);
  await stop("full");
  writeFileSync(configPath, JSON.stringify({ ...config, History: { Mode: "archive" } }));
  await start("full");
  const archivalFull = status("full");
  assert.equal(archivalFull.Retention.Mode, "archive");
  assert.equal(archivalFull.Retention.Witness, 0);
  assert.equal(archivalFull.Retention.CLState, 0);
  assert.equal(archivalFull.Retention.State, 0);
  assert.equal(archivalFull.Ranges.WitnessPrunedThrough, expected.H - 2);
  assert.deepEqual(archivalFull.Head, expected);
  assert.throws(
    () => command("full", "history prune-witnesses", "--from", "5", "--to", "5"),
    /404/,
  );
  assert.deepEqual((await api(root, "full", "/archive/" + expected.H)).Head, expected);
  replay(
    join(root, "offline"),
    exported,
    expected.H,
    "--expected-head",
    join(exported, "head.json"),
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
    {
      stdio: "inherit",
      env: { ...process.env, METIS_REPLAY_HISTORY_DIR: exported },
    },
  );
  console.log(JSON.stringify({ recovered: prefix.H, head: expected }));
} finally {
  await Promise.all([...nodes.keys()].map((name) => stop(name)));
  rmSync(root, { recursive: true, force: true });
}
