// Manage the local development network from the repository root.
import { freshNetworkFiles } from "../genesis/package.mjs";
import { execFileSync, spawn, spawnSync } from "node:child_process";
import { once } from "node:events";
import {
  closeSync,
  copyFileSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  openSync,
  readFileSync,
  renameSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { request } from "node:http";
import { text } from "node:stream/consumers";
import { dirname, join, resolve } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import { parseArgs } from "node:util";

export const nodes = ["relay-a", "relay-b", "validator", "sequencer-a", "sequencer-b"];
const binary = resolve("build/metis-node");
const memberBinary = resolve("build/metis-devnet");
const memberCommand = ["run"];

export const publicNodes = [...nodes, "archive", "archive-b", "full"];

// The replayed Gloas prefix publishes EL #25 (base fee 35,497,794, blob base fee 1).
// The fixture's DA parameters give ceil(1 + 35497794 / 1000) wei per DA gas.
export const fixturePublishedL1 = { executionNumber: 25, daGasPrice: 35_499n };

function readTopology(root, publicNetwork) {
  const configs = new Map();
  for (const name of [...publicNodes, "validator-next"]) {
    const path = join(root, name, "network.json");
    if (!existsSync(path)) continue;
    const config = JSON.parse(readFileSync(path, "utf8"));
    if (config.Network)
      throw Error(
        "standalone node configuration in " +
          path +
          "; use metis-node run --datadir " +
          JSON.stringify(dirname(path)),
      );
    if ((config.Public ?? false) !== publicNetwork) {
      throw Error("devnet mode differs from existing configuration in " + path);
    }
    configs.set(name, config);
  }
  let members = publicNetwork ? publicNodes : nodes;
  if (
    !publicNetwork &&
    !configs.has("relay-b") &&
    configs.get("validator")?.Gateways?.length === 1
  ) {
    members = nodes.filter((name) => name !== "relay-b");
  }
  // The handover scenario reassigns the second Sequencer's directory and ports.
  if (!configs.has("sequencer-b") && configs.has("validator-next")) {
    members = members.map((name) => (name === "sequencer-b" ? "validator-next" : name));
  }
  return { publicNetwork, members, initialized: members.every((name) => configs.has(name)) };
}

export function prepareFixture(root, port, publicNetwork = false) {
  return prepare(root, port, publicNetwork, "spec/testvectors/source-history.tar.gz");
}

export function prepare(root, port, publicNetwork = false, fixture) {
  prepareNetwork(root, port, readTopology(root, publicNetwork), fixture);
}

function prepareNetwork(root, port, { publicNetwork, initialized }, fixture) {
  const source = join(root, "source");
  mkdirSync(source, { recursive: true });
  if (!existsSync(join(source, "commitments.json"))) {
    if (fixture) {
      execFileSync("tar", ["-xzf", fixture, "-C", source], { stdio: "inherit" });
    } else {
      for (const name of ["authority.json", "evidence.json"]) {
        const target = join(source, name);
        if (!existsSync(target)) copyFileSync(join("spec/genesis", name), target);
      }
      if (!existsSync(join(source, "manifest.json"))) {
        execFileSync(memberBinary, ["manifest", "--network", source]);
      }
      const candidate = execFileSync(binary, ["genesis", "generate", "--network", source]);
      const target = join(source, "commitments.json");
      writeFileSync(target + ".new", candidate);
      renameSync(target + ".new", target);
    }
  }
  if (!initialized) {
    const args = ["init", "--dir", root];
    if (publicNetwork) args.push("--public");
    if (port !== undefined) args.push("--base-port", port);
    execFileSync(memberBinary, args, { stdio: "inherit" });
  }
}

function livePid(directory) {
  let pid;
  try {
    pid = Number(readFileSync(join(directory, "pid"), "utf8"));
  } catch (error) {
    if (error.code === "ENOENT") return;
    throw error;
  }
  if (!Number.isSafeInteger(pid) || pid <= 0) throw Error("invalid pid in " + directory);
  const ps = spawnSync("ps", ["-ww", "-p", String(pid), "-o", "command="], { encoding: "utf8" });
  if (ps.error) throw ps.error;
  const memberPrefix =
    [memberBinary, ...memberCommand, "--dir", directory, "--network"].join(" ") + " ";
  if (ps.status === 0 && ps.stdout.trimStart().startsWith(memberPrefix)) return pid;
}

export async function start(
  root,
  name,
  source = join(root, "source"),
  bootstrap = existsSync(join(source, "2.ssz")) ? 2 : 0,
  readyTimeoutMs = 30_000,
) {
  // The CLI and fixture scripts must match the same --dir in the running command.
  const directory = resolve(root, name);
  const { AdminPort } = JSON.parse(readFileSync(join(directory, "network.json"), "utf8"));
  const pidPath = join(directory, "pid");
  let pid = livePid(directory);
  let child;
  if (!pid) {
    const log = openSync(join(directory, "node.log"), "a");
    try {
      child = spawn(
        memberBinary,
        [
          ...memberCommand,
          "--dir",
          directory,
          "--network",
          source,
          "--bootstrap",
          String(bootstrap),
        ],
        {
          detached: true,
          stdio: ["ignore", log, log],
        },
      );
      await once(child, "spawn");
      pid = child.pid;
      writeFileSync(pidPath, String(pid));
      child.unref();
    } finally {
      closeSync(log);
    }
  }
  const deadline = performance.now() + readyTimeoutMs;
  while (performance.now() < deadline) {
    if (livePid(directory) !== pid) {
      rmSync(pidPath, { force: true });
      throw Error(name + " exited before startup completed. See " + join(directory, "node.log"));
    }
    // Another devnet may already own this port.
    try {
      const reply = await fetch("http://127.0.0.1:" + AdminPort + "/ready", {
        signal: AbortSignal.timeout(500),
      });
      if (reply.ok && (await reply.text()).trim() === String(pid)) return;
    } catch (error) {
      if (!(error instanceof TypeError) && error.name !== "TimeoutError") throw error;
    }
    await sleep(100);
  }
  if (child) await stop(root, name);
  throw Error(name + " did not become ready. See " + join(directory, "node.log"));
}

export async function stop(root, name) {
  const directory = resolve(root, name);
  const pid = livePid(directory);
  if (!pid) {
    rmSync(join(directory, "pid"), { force: true });
    return;
  }
  try {
    process.kill(pid, "SIGTERM");
  } catch (error) {
    if (error.code !== "ESRCH") throw error;
  }
  // The admin server alone can spend 15s draining requests, before database close.
  const deadline = performance.now() + 60_000;
  while (livePid(directory) === pid) {
    if (performance.now() >= deadline)
      throw Error(name + " did not shut down. See " + join(directory, "node.log"));
    await sleep(100);
  }
  rmSync(join(directory, "pid"), { force: true });
}

export async function waitFor(check, description, timeout = 90_000) {
  const deadline = performance.now() + timeout;
  while (performance.now() < deadline) {
    try {
      const result = await check();
      if (result) return result;
    } catch (error) {
      if (!(error instanceof TypeError && error.cause) && error.name !== "TimeoutError")
        throw error;
    }
    await sleep(200);
  }
  throw Error("timed out waiting for " + description);
}

export async function api(root, name, path, data) {
  const config = JSON.parse(readFileSync(join(root, name, "network.json"), "utf8"));
  const port = path === "/" ? config.RPC.HTTPPort : config.AdminPort;
  const response = await fetch("http://127.0.0.1:" + port + path, {
    method: data === undefined ? "GET" : "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
    signal: AbortSignal.timeout(12_000),
  });
  if (!response.ok)
    throw Error(
      name +
        " " +
        path +
        " returned HTTP " +
        response.status +
        ": " +
        (await response.text()).trim(),
    );
  return response.json();
}

export function writeArchiveRecord(directory, height, block) {
  const decode = (value, field) => {
    const bytes = Buffer.from(value, "base64");
    if (bytes.toString("base64") !== value) throw Error("invalid base64 in " + field);
    return bytes;
  };
  for (const [field, suffix] of Object.entries({
    Record: "ssz",
    Witness: "witness.rlp",
    Source: "history.json",
    Header: "header.rlp",
    BAL: "bal.rlp",
  })) {
    if (!block[field]) continue;
    writeFileSync(join(directory, height + "." + suffix), decode(block[field], field));
  }
  const writeRequests = (suffix, requests) => {
    const raw = (requests ?? []).map((value) => "0x" + decode(value, suffix).toString("hex"));
    writeFileSync(join(directory, height + suffix), JSON.stringify(raw) + "\n");
  };
  if (block.Header) writeRequests(".requests.json", block.Requests);
  if (block.Candidate) {
    writeFileSync(
      join(directory, height + ".candidate-header.rlp"),
      decode(block.Candidate.Header, "Candidate.Header"),
    );
    writeRequests(".candidate-requests.json", block.Candidate.Requests);
  }
}

export async function exportHistory(root, name, height, target, source = join(root, "source")) {
  mkdirSync(dirname(target), { recursive: true });
  if (existsSync(target)) throw Error("export destination already exists: " + target);
  const stage = mkdtempSync(target + ".tmp-");
  try {
    for (const file of freshNetworkFiles) copyFileSync(join(source, file), join(stage, file));
    const records = execFileSync(binary, ["genesis", "inspect", "records", "--network", stage]);
    writeFileSync(join(stage, "genesis_state.json"), records);
    const { GenesisBlockID } = JSON.parse(readFileSync(join(stage, "commitments.json"), "utf8"));
    let head;
    for (let h = 1; h <= height; h++) {
      const block = await api(root, name, "/archive/" + h);
      if (block.GenesisBlockID !== GenesisBlockID)
        throw Error("archive node Genesis differs from selected network");
      writeArchiveRecord(stage, h, block);
      head = block.Head;
    }
    writeFileSync(join(stage, "head.json"), JSON.stringify(head) + "\n");
    renameSync(stage, target);
  } catch (error) {
    rmSync(stage, { recursive: true, force: true });
    throw error;
  }
}

async function main() {
  const {
    values,
    positionals: [action, ...selected],
  } = parseArgs({
    allowPositionals: true,
    options: {
      dir: { type: "string" },
      "base-port": { type: "string" },
      public: { type: "boolean" },
      height: { type: "string" },
      from: { type: "string" },
      to: { type: "string" },
      output: { type: "string" },
      network: { type: "string" },
      help: { type: "boolean", short: "h" },
    },
  });
  const usage =
    "node tools/devnet/network.mjs <start|stop|restart|status|export|prune> [nodes...] [--public] [--dir DIR] [--base-port PORT] [--height H --output DIR [--network DIR]] [--from H --to H]";
  if (values.help) return console.log(usage);
  if (!["start", "stop", "restart", "status", "export", "prune"].includes(action))
    throw Error(usage);
  const root = resolve(values.dir ?? (values.public ? "build/public-devnet" : "build/core-devnet"));
  const topology = readTopology(root, values.public ?? false);
  if (selected.some((name) => !topology.members.includes(name))) throw Error("unknown node");
  if (values.network && action !== "export") throw Error("--network requires export");
  if (action === "prune") {
    if (
      !values.public ||
      selected.length !== 1 ||
      selected[0] !== "full" ||
      !/^[1-9]\d*$/.test(values.from) ||
      !/^[1-9]\d*$/.test(values.to)
    )
      throw Error("prune requires --public full --from H --to H");
    const directory = join(root, "full");
    const pid = livePid(directory);
    if (!pid || (await api(root, "full", "/ready")) !== pid)
      throw Error("configured Full is not running");
    const { AdminPort } = JSON.parse(readFileSync(join(directory, "network.json"), "utf8"));
    // Both genesis replays must finish before the server sends response headers.
    const req = request({
      host: "127.0.0.1",
      port: AdminPort,
      path: "/prune/" + values.from + "/" + values.to,
      method: "POST",
      timeout: 0,
    });
    const reply = once(req, "response");
    req.end();
    const [response] = await reply;
    const body = await text(response);
    if (response.statusCode !== 200)
      throw Error("prune returned HTTP " + response.statusCode + ": " + body);
    process.stdout.write(body);
    return;
  }
  if (action === "export") {
    const height = Number(values.height);
    if (selected.length !== 1 || !values.output || !Number.isSafeInteger(height) || height < 1) {
      throw Error("export requires one node, positive --height and --output");
    }
    return exportHistory(root, selected[0], height, resolve(values.output), values.network);
  }
  if (action === "start" || action === "restart")
    prepareNetwork(root, values["base-port"], topology);
  const members = selected.length ? selected : topology.members;
  if (action === "stop") {
    // Signal all members before waiting. One slow exit must not strand the rest.
    const results = await Promise.allSettled(members.map((name) => stop(root, name)));
    const failures = results.flatMap((r) => (r.status === "rejected" ? [r.reason] : []));
    if (failures.length) throw new AggregateError(failures, "Failed to stop devnet members");
    return;
  }
  for (const name of members) {
    if (action === "restart") await stop(root, name);
    if (action === "start" || action === "restart") await start(root, name);
    if (action === "status") {
      const state = livePid(join(root, name))
        ? await api(root, name, "/head").catch(() => "starting or unavailable")
        : "stopped";
      console.log(name, typeof state === "string" ? state : JSON.stringify(state));
    }
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) await main();
