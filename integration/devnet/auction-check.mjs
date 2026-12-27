// Public devnet acceptance for active auction visibility and selected responsibility.
import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import { once } from "node:events";
import {
  closeSync,
  copyFileSync,
  mkdirSync,
  existsSync,
  mkdtempSync,
  openSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  api,
  exportHistory,
  prepareFixture,
  start,
  stop,
  waitFor,
} from "../../tools/devnet/network.mjs";

const root = mkdtempSync(join(tmpdir(), "metis-auction-"));
const members = ["relay-a", "relay-b", "full", "archive", "archive-b", "validator"];
const peers = [];
const mark = (action, height) => writeFileSync(join(root, action + "-" + height), "");
const read = (name, path) => api(root, name, path);
const failures = [];
try {
  prepareFixture(root, process.env.METIS_AUCTION_BASE_PORT ?? "25050", true);
  for (const name of members.slice(0, -1)) await start(root, name);
  for (const name of ["sequencer-a", "sequencer-b"]) {
    const dir = join(root, name);
    const log = openSync(join(dir, "node.log"), "a");
    try {
      const child = spawn(
        "build/metis-auction-peer",
        ["-test.run=^TestAuctionPeer$", "-auction-peer-dir", dir],
        {
          stdio: ["ignore", log, log],
        },
      );
      peers.push({ child, exit: once(child, "exit") });
    } finally {
      closeSync(log);
    }
  }
  await start(root, "validator");
  const { AdminPort: validatorPort } = JSON.parse(
    readFileSync(join(root, "validator", "network.json")),
  );
  const decisions = [
    [3, "NORMAL"],
    [4, "INVALID_PAYLOAD"],
    [5, "NO_REVEAL"],
  ];
  const rounds = [];
  for (const [h, result] of decisions) {
    await waitFor(
      async () => (await read("full", "/head")).H === h - 1,
      "installed auction parent",
    );
    mark("begin", h);
    const selection = await waitFor(async () => {
      const s = await read("full", "/public");
      return s.Selection.Height === h && s.ObservedParent === h - 1 && s.Selection;
    }, "verified frozen selection before installation");
    if (h === 3) {
      await waitFor(() => existsSync(join(root, "live-3")), "original delivery circuit authorized");
      await Promise.all(["relay-a", "relay-b"].map((n) => stop(root, n)));
      await stop(root, "validator");
      assert.equal((await read("full", "/head")).H, 2);
      await start(root, "relay-b");
      await start(root, "validator");
    }
    mark("recover", h);
    await waitFor(
      async () => (await read("full", "/public")).Recovery.Height === h,
      "verified original signed recovery",
    );
    if (h !== 5) mark("release", h);
    await waitFor(
      async () => (await read("full", "/head")).H >= h,
      "installed recovered decision at H" + h,
    );
    const status = await read("full", "/public");
    assert.equal(status.Recovery.Height, h);
    assert.equal(status.Recovery.Auction, selection.Auction);
    assert.equal(status.Recovery.Selection, selection.Selection);
    rounds.push(status.Recovery);
    const full = (await read("full", "/archive/" + h)).Head;
    assert.equal(full.H, h);
    assert.equal(full.E, 2);
    await waitFor(
      async () => (await read("archive", "/head")).H >= h,
      "Archive installed decision",
    );
    assert.deepEqual((await read("archive", "/archive/" + h)).Head, full);
    // Check each kind when it first occurs after restart. Once H5 jails the
    // remaining Sequencer, Validator builds can increment NORMAL again.
    const metrics = (
      await (await fetch("http://127.0.0.1:" + validatorPort + "/metrics")).text()
    ).split("\n");
    const kind = result.toLowerCase();
    assert.ok(metrics.includes(`metis_results_signed_total{kind="${kind}"} 1`), kind);
    assert.ok(metrics.includes(`metis_blocks_installed_total{kind="${kind}"} 1`), kind);
    if (h === 5) {
      assert.ok(metrics.includes('metis_node_info{role="validator"} 1'));
      assert.ok(
        metrics.some((line) => line.startsWith('metis_relay_fallbacks_total{operation="reveal"} ')),
      );
    }
    if (h === 3) {
      await start(root, "relay-a");
      await stop(root, "archive-b");
      await assert.rejects(api(root, "full", "/prune/3/3", {}), /HTTP (409|503)/);
      assert.deepEqual((await read("full", "/archive/3")).Head, full);
      await start(root, "archive-b");
      await waitFor(
        async () => (await read("archive-b", "/head")).H === h,
        "second Archive replay",
      );
      for (const node of ["archive", "archive-b"])
        await assert.rejects(api(root, node, "/prune/3/3", {}), /HTTP 404/);
      await assert.rejects(api(root, "full", "/prune/1/4", {}), /HTTP 400/);
      const { AdminPort } = JSON.parse(readFileSync(join(root, "full", "network.json"), "utf8"));
      // A stopped devnet may still point to the running Full's management port.
      const other = join(root, "stopped");
      mkdirSync(join(other, "full"), { recursive: true });
      copyFileSync(join(root, "full", "network.json"), join(other, "full", "network.json"));
      assert.throws(
        () =>
          execFileSync(
            process.execPath,
            [
              "tools/devnet/network.mjs",
              "prune",
              "--public",
              "full",
              "--dir",
              other,
              "--from",
              "3",
              "--to",
              "3",
            ],
            { stdio: "pipe" },
          ),
        /configured Full is not running/,
      );
      const crossOrigin = await fetch("http://127.0.0.1:" + AdminPort + "/prune/3/3", {
        method: "POST",
        headers: { "Sec-Fetch-Site": "cross-site" },
      });
      assert.equal(crossOrigin.status, 403);
      assert.deepEqual((await read("full", "/archive/3")).Head, full);
      const checked = await waitFor(async () => {
        try {
          return await api(root, "full", "/prune/3/3", {});
        } catch (error) {
          if (!error.message.includes("returned HTTP 503:")) throw error;
          return false;
        }
      }, "Full can reach both Archives and independently replay H3");
      assert.deepEqual(checked.Head, full);
      assert.deepEqual(
        checked.Archives,
        await Promise.all(["archive", "archive-b"].map(async (n) => (await read(n, "/public")).ID)),
      );
      await stop(root, "full");
      await start(root, "full");
      await assert.rejects(read("full", "/archive/3"), /HTTP 404/);
      assert.deepEqual(await read("full", "/head"), full);
    }
  }
  await waitFor(async () => (await read("archive-b", "/head")).H >= 5, "second archive through H5");
  const h5 = (await read("archive-b", "/archive/5")).Head;
  for (const [from, to] of [
    [2, 4],
    [2, 4],
    [5, 5],
  ]) {
    const args = [
      "tools/devnet/network.mjs",
      "prune",
      "--public",
      "full",
      "--dir",
      root,
      "--from",
      String(from),
      "--to",
      String(to),
    ];
    // A restarted peer can interrupt a transfer. Only a reported 503
    // permits retrying the identical range. Conflicts fail immediately.
    const checked = await waitFor(() => {
      try {
        return JSON.parse(
          execFileSync(process.execPath, args, { encoding: "utf8", stdio: "pipe" }),
        );
      } catch (error) {
        if (!error.stderr?.includes("prune returned HTTP 503:")) throw error;
        return false;
      }
    }, `Full can replay H${from} through H${to} from both Archives`);
    assert.equal(checked.From, from);
    assert.equal(checked.To, to);
    assert.deepEqual(checked.Head, (await read("archive", "/archive/" + to)).Head);
    for (let h = from; h <= to; h++)
      await assert.rejects(read("full", "/archive/" + h), /HTTP 404/);
    assert.deepEqual(
      (await read("full", "/archive/1")).Head,
      (await read("archive", "/archive/1")).Head,
    );
    if (to === 4) assert.deepEqual((await read("full", "/archive/5")).Head, h5);
  }
  const archive = join(root, "export");
  await exportHistory(root, "archive", 5, archive);
  writeFileSync(join(archive, "observed-auctions.json"), JSON.stringify(rounds));
  execFileSync(
    "go",
    [
      "run",
      "./cmd/metis-node",
      "replay",
      "signed",
      "--network",
      archive,
      "--records",
      archive,
      "--datadir",
      join(root, "offline"),
      "--through",
      "5",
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
      "active_auction_history",
      "--",
      "--ignored",
    ],
    { stdio: "inherit", env: { ...process.env, METIS_REPLAY_HISTORY_DIR: archive } },
  );
  await stop(root, "validator");
  execFileSync("go", ["test", "./node", "-count=1", "-run", "^TestArchivedCircuitJudgment$"], {
    stdio: "inherit",
    env: { ...process.env, METIS_AUCTION_ARCHIVE: root },
  });
  console.log(
    JSON.stringify({
      heights: decisions.map(([h]) => h),
      results: decisions.map(([, result]) => result),
      rounds: rounds.map((r) => r.Round),
    }),
  );
} catch (e) {
  failures.push(e);
}
for (const p of peers) p.child.kill("SIGTERM");
for (const result of await Promise.allSettled([
  ...peers.map((p) => p.exit),
  ...members.map((n) => stop(root, n)),
])) {
  if (result.status === "rejected") failures.push(result.reason);
}
if (failures.length) throw new AggregateError(failures, "Auction acceptance failed: " + root);
rmSync(root, { recursive: true, force: true });
