// Summarize paired recovery samples and verify every measured archive read.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { decimal, median } from "../benchmark-stats.mjs";
import { blobBytes } from "../blob-packing.mjs";

const [directory, ...args] = process.argv.slice(2);
assert.ok(
  args.length === 3 &&
    args.every((arg) => /^[1-9]\d*$/.test(arg) && Number.isSafeInteger(Number(arg))),
  "usage: summarize.mjs DIR SAMPLES COVERAGE_ITERATIONS ARCHIVE_ITERATIONS",
);
const [samples, coverage, archive] = args.map(Number);
const iterations = { coverage, archive };
const sizes = [1, 9, 128, 129, 133];
const manifestBytes = 320;

function load(variant) {
  const results = new Map();
  for (const n of sizes) {
    for (const path of Object.keys(iterations)) {
      results.set(`BenchmarkDARecovery/${n}/${path}`, { cpu: [], gets: "-", bytes: "-" });
    }
  }
  // Each invocation emits all five sizes for one path. A repeated row
  // must not make up for a missing measurement in another round.
  const round = new Set();
  for (const line of readFileSync(join(directory, `${variant}.txt`), "utf8").split("\n")) {
    const [name, count, ...values] = line.trim().split(/\s+/);
    if (!name.startsWith("BenchmarkDARecovery/")) continue;
    const result = results.get(name);
    assert.ok(result, line);
    assert.ok(!round.has(name), "duplicate measurement: " + name);
    round.add(name);
    if (round.size === results.size) round.clear();
    const [, size, path] = name.split("/");
    assert.equal(count, String(iterations[path]), line);
    assert.equal(values.length % 2, 0, line);
    const metrics = new Map();
    for (let i = 0; i < values.length; i += 2) {
      const unit = values[i + 1];
      assert.match(values[i], /^\d+(?:\.\d+)?(?:[eE][+-]?\d+)?$/, line);
      const value = Number(values[i]);
      assert.ok(!metrics.has(unit) && Number.isFinite(value) && value >= 0, line);
      metrics.set(unit, value);
    }
    if (path === "archive") {
      const n = Number(size);
      const flat = variant === "old";
      result.gets = metrics.get("S3-GET/op");
      result.bytes = metrics.get("S3-B/op");
      assert.equal(result.gets, flat ? n + 1 : n, line);
      assert.equal(result.bytes, n * blobBytes + (flat ? manifestBytes : 0), line);
    }
    assert.ok(metrics.has("CPU-us/op"), line);
    result.cpu.push(metrics.get("CPU-us/op"));
  }
  for (const [name, result] of results) {
    assert.equal(result.cpu.length, samples, `${variant}: ${name}`);
  }
  return results;
}

const cpu = (values) => decimal(median(values), 2);

const old = load("old");
const current = load("current");
console.log(
  "Blobs\tPath\tOld CPU us\tNew CPU us\tOld S3 GET\tNew S3 GET\tOld S3 bytes\tNew S3 bytes",
);
for (const n of sizes) {
  for (const path of Object.keys(iterations)) {
    const name = `BenchmarkDARecovery/${n}/${path}`;
    const a = old.get(name);
    const b = current.get(name);
    console.log([n, path, cpu(a.cpu), cpu(b.cpu), a.gets, b.gets, a.bytes, b.bytes].join("\t"));
  }
}
