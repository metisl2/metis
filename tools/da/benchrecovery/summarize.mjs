// Summarize paired recovery samples and verify every measured archive read.
import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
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

const raw = join(directory, "samples");
assert.equal(readdirSync(raw).length, samples * 4, "expected two paths per variant and round");

function readSample(variant, round, path, results) {
  const file = `${variant}-${round}.${path}.txt`;
  const lines = readFileSync(join(raw, file), "utf8").trimEnd().split(/\r?\n/);
  assert.equal(lines.pop(), "PASS", `${file}: incomplete or failed benchmark`);
  const missing = new Set(sizes.map((n) => `BenchmarkDARecovery/${n}/${path}`));
  for (const line of lines) {
    if (!line.trim() || /^(goos|goarch|pkg|cpu): /.test(line)) continue;
    const [name, count, ...values] = line.trim().split(/\s+/);
    assert.ok(missing.delete(name), `${file}: unexpected or duplicate measurement: ${name}`);
    const result = results.get(name);
    const [, size] = name.split("/");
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
  assert.equal(missing.size, 0, `${file}: missing ${[...missing].join(", ")}`);
}

function load(variant) {
  const results = new Map();
  for (const n of sizes) {
    for (const path of Object.keys(iterations)) {
      results.set(`BenchmarkDARecovery/${n}/${path}`, { cpu: [], gets: "-", bytes: "-" });
    }
  }
  for (let round = 1; round <= samples; round++) {
    for (const path of Object.keys(iterations)) readSample(variant, round, path, results);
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
