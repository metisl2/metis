// Sample successful installations on an uninterrupted Core or Public development network.
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  nodes as coreNodes,
  publicNodes,
  prepareFixture,
  start,
  stop,
  waitFor,
  api,
} from "../../tools/devnet/network.mjs";

const publicNetwork = process.argv.includes("--public");
const nodes = publicNetwork ? publicNodes : coreNodes;
const root = mkdtempSync(join(tmpdir(), "metis-progress-"));
const order = [...nodes.filter((name) => name !== "validator"), "validator"];
const operations = [
  "routing/lookup",
  "routing/register",
  "auction/open",
  "history/signed-replay",
  "history/publish",
  "head-update",
];
async function statusCounts(counts) {
  return Promise.all(
    nodes.map(async (name) => {
      const { AdminPort } = JSON.parse(readFileSync(join(root, name, "network.json")));
      const response = await fetch("http://127.0.0.1:" + AdminPort + "/metrics");
      assert.ok(response.ok, name);
      const metrics = await response.text();
      assert.match(metrics, /^metis_node_info/m);
      const outbound = metrics
        .split("\n")
        .filter(
          (line) =>
            line.startsWith("metis_p2p_request_duration_seconds_count{") &&
            line.includes('direction="outbound"'),
        );
      const total = (op, okOnly = false) =>
        outbound
          .filter(
            (line) =>
              line.includes('operation="' + op + '"') && (!okOnly || line.includes('result="ok"')),
          )
          .reduce((sum, line) => sum + Number(line.split(" ").at(-1)), 0);
      counts[name] = Object.fromEntries(operations.map((op) => [op, total(op)]));
      counts[name].successfulOpenExchanges = total("auction/open", true);
      return total("status");
    }),
  );
}
try {
  prepareFixture(
    root,
    process.argv.slice(2).find((arg) => arg !== "--public") ?? "27820",
    publicNetwork,
  );
  for (const name of order) await start(root, name);
  const installs = (name) =>
    readFileSync(join(root, name, "node.log"), "utf8")
      .split("\n")
      .flatMap((line) => {
        const match = /^time=(\S+).*msg="head installed".*height=(\d+) /.exec(line);
        return match && Number(match[2]) > 2
          ? [{ at: Date.parse(match[1]), h: Number(match[2]) }]
          : [];
      });
  await waitFor(
    () => nodes.every((name) => installs(name).some(({ h }) => h >= 3)),
    "all members through H3",
  );
  if (publicNetwork) {
    await waitFor(
      async () => (await api(root, "full", "/public")).Mesh >= 2,
      "Full GossipSub mesh",
    );
  }
  const before = {},
    requests = {};
  const heights = () => Object.fromEntries(nodes.map((name) => [name, installs(name).at(-1).h]));
  const beforeHeights = heights();
  const initial = await statusCounts(before);
  assert.ok(
    initial.some((n) => n > 0),
    "missing outbound Status telemetry",
  );
  const startedAt = performance.now();
  for (let height = 4; height <= 23; height++) {
    await waitFor(() => installs("validator").some(({ h }) => h >= height), "validator H" + height);
  }
  for (const name of nodes) {
    await waitFor(() => installs(name).some(({ h }) => h >= 23), name + " H23");
  }
  const final = await statusCounts(requests);
  const afterHeights = heights();
  for (const name of nodes) {
    for (const op of Object.keys(requests[name])) requests[name][op] -= before[name][op];
  }
  const elapsedMs = Math.round(performance.now() - startedAt);
  const statusRequests = Object.fromEntries(nodes.map((name, i) => [name, final[i] - initial[i]]));
  assert.ok(elapsedMs > 30000);
  assert.equal(
    Object.values(statusRequests).reduce((total, n) => total + n, 0),
    0,
    "unexpected Status traffic during uninterrupted production: " + JSON.stringify(statusRequests),
  );
  const samples = installs("validator").slice(0, 21);
  assert.equal(samples.length, 21, "incomplete H3–H23 installation window");
  assert.equal(samples[0].h, 3, "missing validator H3");
  const intervals = samples.slice(1).map(({ at, h }, i) => {
    assert.equal(h, samples[i].h + 1);
    return at - samples[i].at;
  });
  const sorted = intervals.toSorted((a, b) => a - b);
  const percentile = (p) => sorted[Math.ceil(p * sorted.length) - 1];
  const log = readFileSync(join(root, "validator", "node.log"), "utf8");
  const preparation = Array.from(log.matchAll(/msg="auction prepared".*elapsed_us=(\d+)/g), (m) =>
    Number(m[1]),
  );
  assert.ok(preparation.length >= intervals.length, "missing auction preparation samples");
  const coldStartUs = preparation.shift();
  preparation.sort((a, b) => a - b);
  const prepareUs = {
    coldStartUs,
    slowestTargetUs: Math.max(
      ...Array.from(log.matchAll(/msg="auction prepared".*slowest_us=(\d+)/g), (m) => Number(m[1])),
    ),
    samples: preparation.length,
    ...Object.fromEntries(
      [50, 95, 99].map((p) => [
        "p" + p,
        preparation[Math.ceil((p * preparation.length) / 100) - 1],
      ]),
    ),
  };
  const failures = log
    .split("\n")
    .filter(
      (line) =>
        line.includes('msg="production failed"') &&
        Date.parse(line.slice(5).split(" ")[0]) > samples[0].at &&
        Date.parse(line.slice(5).split(" ")[0]) <= samples.at(-1).at,
    ).length;
  console.log(
    JSON.stringify({
      publicNetwork,
      prepareUs,
      requests,
      initial,
      elapsedMs,
      counterWindow: { beforeHeights, afterHeights },
      statusRequests,
      intervalsMs: intervals,
      p50: percentile(0.5),
      p95: percentile(0.95),
      p99: percentile(0.99),
      installed: intervals.length,
      failedAttempts: failures,
    }),
  );
  assert.equal(failures, 0, "failed Auction during uninterrupted production");
} finally {
  for (const name of order.reverse()) await stop(root, name);
  rmSync(root, { recursive: true, force: true });
}
