// Sample successful installations on an uninterrupted five-member development network.
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { nodes, prepareFixture, start, stop, waitFor } from "../../tools/devnet/network.mjs";

const root = mkdtempSync(join(tmpdir(), "metis-progress-"));
const order = [...nodes.filter((name) => name !== "validator"), "validator"];
try {
  prepareFixture(root, process.argv[2] ?? "27820");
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
  for (let height = 3; height <= 23; height++) {
    await waitFor(() => installs("validator").some(({ h }) => h >= height), "validator H" + height);
  }
  for (const name of nodes) {
    await waitFor(() => installs(name).some(({ h }) => h >= 23), name + " H23");
  }
  const samples = installs("validator").slice(0, 21);
  const intervals = samples.slice(1).map(({ at, h }, i) => {
    assert.equal(h, samples[i].h + 1);
    return at - samples[i].at;
  });
  const sorted = intervals.toSorted((a, b) => a - b);
  const percentile = (p) => sorted[Math.ceil(p * sorted.length) - 1];
  const log = readFileSync(join(root, "validator", "node.log"), "utf8");
  const failures = log
    .split("\n")
    .filter(
      (line) =>
        line.includes('msg="auction failed"') &&
        Date.parse(line.slice(5).split(" ")[0]) > samples[0].at &&
        Date.parse(line.slice(5).split(" ")[0]) <= samples.at(-1).at,
    ).length;
  console.log(
    JSON.stringify({
      intervalsMs: intervals,
      p50: percentile(0.5),
      p95: percentile(0.95),
      p99: percentile(0.99),
      installed: intervals.length,
      failedAttempts: failures,
    }),
  );
} finally {
  for (const name of order.reverse()) await stop(root, name);
  rmSync(root, { recursive: true, force: true });
}
