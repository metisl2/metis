import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  realpathSync,
  rmSync,
  writeFileSync,
  truncateSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { decimal, median } from "./benchmark-stats.mjs";

function workdir(t) {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "da benchmark ")));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function run(script, args, options) {
  return execFileSync(process.execPath, [join(import.meta.dirname, script), ...args], {
    encoding: "utf8",
    stdio: "pipe",
    ...options,
  });
}

test("benchmark decimals preserve binary rounding and the CSV fractional digit", () => {
  assert.equal(decimal(2.675, 2), "2.67");
  assert.equal(decimal(1.125, 2), "1.12");
  assert.equal(decimal(100 / 2000000, 1, 4), "0.0001");
  assert.equal(decimal(0, 1, 4), "0.0");
  assert.equal(median([4, 2, 12, 1]), 3);
});

test("recovery validates each process before pairing rounds and taking medians", (t) => {
  const dir = workdir(t);
  const samples = join(dir, "samples");
  mkdirSync(samples);
  const summarize = () => run("benchrecovery/summarize.mjs", [dir, "3", "5000", "3"]);
  for (const variant of ["old", "current"]) {
    for (const [i, cpu] of [10, 1.125, 0.1].entries()) {
      for (const path of ["coverage", "archive"]) {
        const lines = ["goos: linux", "goarch: amd64", "pkg: l1sync", "cpu: test"];
        for (const n of [1, 9, 128, 129, 133]) {
          const gets = variant === "old" ? n + 1 : n;
          const bytes = n * 131072 + (variant === "old" ? 320 : 0);
          const reads = path === "archive" ? ` ${bytes} S3-B/op ${gets} S3-GET/op` : "";
          const count = path === "archive" ? 3 : 5000;
          lines.push(`BenchmarkDARecovery/${n}/${path} ${count} 55 ns/op ${cpu} CPU-us/op${reads}`);
        }
        lines.push("PASS", "");
        writeFileSync(join(samples, `${variant}-${i + 1}.${path}.txt`), lines.join("\n"));
      }
    }
  }
  const output = summarize().trimEnd().split("\n");
  assert.equal(output.length, 11);
  assert.equal(output[1], "1\tcoverage\t1.12\t1.12\t-\t-\t-\t-");
  assert.equal(output.at(-1), "133\tarchive\t1.12\t1.12\t134\t133\t17432896\t17432576");
  assert.throws(
    () => run("benchrecovery/summarize.mjs", [dir, "9007199254740992", "5000", "3"]),
    /usage/,
  );

  const first = join(samples, "old-1.coverage.txt");
  const second = join(samples, "old-2.coverage.txt");
  const archive = join(samples, "old-1.archive.txt");
  const raw = readFileSync(first, "utf8");
  const next = readFileSync(second, "utf8");
  const reads = readFileSync(archive, "utf8");
  // Moving a measurement keeps all totals intact but leaves four rows in
  // the first process and six in the second. Both must fail independently.
  const row = raw.match(/BenchmarkDARecovery\/1\/coverage.*\n/)[0];
  writeFileSync(first, raw.replace(row, ""));
  writeFileSync(second, next.replace("PASS", row + "PASS"));
  assert.throws(summarize, /old-1.coverage.txt: missing BenchmarkDARecovery\/1\/coverage/);
  writeFileSync(first, raw);
  assert.throws(summarize, /old-2.coverage.txt: unexpected or duplicate/);
  writeFileSync(second, next);

  for (const bad of [
    reads.replace("2 S3-GET", "1 S3-GET"),
    reads.replace("131392 S3-B", "131072 S3-B"),
    reads.replace("archive 3", "archive 2"),
    raw,
  ]) {
    writeFileSync(archive, bad);
    assert.throws(summarize, /BenchmarkDARecovery\//);
  }
  writeFileSync(archive, reads);
  for (const bad of [
    raw.replace("5000", "4999"),
    raw.replace("10 CPU-us/op", "1 CPU-us/op 1 CPU-us/op"),
    raw.replace("10 CPU-us/op", "0x10 CPU-us/op"),
    raw.replace("10 CPU-us/op", "1 ns/op"),
    raw.replace("10 CPU-us/op", "NaN CPU-us/op"),
    raw.replace("10 CPU-us/op", "-1 CPU-us/op"),
  ]) {
    writeFileSync(first, bad);
    assert.throws(summarize, /BenchmarkDARecovery\//);
  }
  for (const end of ["", "FAIL", "FAIL\nPASS", "PASS\nPASS"]) {
    writeFileSync(first, raw.replace("PASS", end));
    assert.throws(summarize, /old-1.coverage.txt/);
  }
  writeFileSync(first, raw);
  const extra = join(samples, "old-4.coverage.txt");
  writeFileSync(extra, raw);
  assert.throws(summarize, /two paths/);
  rmSync(extra);
  rmSync(first);
  assert.throws(summarize, /two paths/);
});

test("publication accepts only the complete set of matching Prepared and Blob inputs", (t) => {
  const cwd = workdir(t);
  const dir = join(cwd, "batches");
  mkdirSync(dir);
  const validate = (...args) => run("benchcoverage/publication/summarize.mjs", args, { cwd });
  const hash = "0x01" + "00".repeat(31);
  const sizes = [
    1, 2, 5, 6, 7, 8, 11, 12, 13, 18, 19, 24, 25, 65, 78, 79, 128, 129, 133, 193, 248, 249, 255,
    256,
  ];
  function prepared(n, overrides = {}) {
    const Manifest = { blobHashesRoot: hash, encodedLength: n * 130048 };
    writeFileSync(
      join(dir, n + ".json"),
      JSON.stringify({
        ID: hash,
        Manifest,
        BlobVersionedHashes: Array(n).fill(hash),
        ...overrides,
      }),
    );
  }
  for (const n of sizes) {
    prepared(n);
    const file = join(dir, n + ".blobs");
    writeFileSync(file, "");
    truncateSync(file, n * 131072);
  }
  validate("--inputs");
  assert.ok(!existsSync(join(cwd, "summary.csv")));
  assert.throws(() => validate("--input"), /usage/);
  for (const bad of [
    { ID: "0x01" },
    { BlobVersionedHashes: [hash] },
    { BlobVersionedHashes: [hash, "bad"] },
    { Manifest: { blobHashesRoot: hash, encodedLength: 130048 } },
  ]) {
    prepared(2, bad);
    assert.throws(() => validate("--inputs"), /AssertionError/);
  }
  prepared(2);
  truncateSync(join(dir, "2.blobs"), 262143);
  assert.throws(() => validate("--inputs"), /262143/);
  truncateSync(join(dir, "2.blobs"), 262144);
  prepared(3);
  assert.throws(() => validate("--inputs"), /3\.json/);
  rmSync(join(dir, "3.json"));
  rmSync(join(dir, "255.blobs"));
  assert.throws(() => validate("--inputs"), /255\.blobs/);
});

test("Go overlays target each snapshot and instrument each Pebble method exactly once", (t) => {
  const work = workdir(t);
  const read = (name) => JSON.parse(readFileSync(join(work, name))).Replace;
  for (const variant of ["old", "current"]) {
    run("benchrecovery/overlay.mjs", [work, variant]);
    const pkg = join(work, variant, "internal/l1sync");
    const source = join(import.meta.dirname, "benchrecovery");
    assert.deepEqual(read(`${variant}-overlay.json`), {
      [join(pkg, "benchmark_recovery_test.go")]: join(source, "recovery_test.go.in"),
      [join(pkg, "benchmark_recovery_variant_test.go")]: join(source, `${variant}_test.go.in`),
    });
  }
  const dir = join(work, "geth/ethdb/pebble");
  mkdirSync(dir, { recursive: true });
  const db = join(dir, "pebble.go");
  const instrument = () => run("instrument-finality.mjs", [work], { cwd: work });
  const methods = [
    ...["Get", "Has", "Put", "Delete", "DeleteRange"].map((s) => `(d *Database) ${s}`),
    ...["Put", "Delete", "DeleteRange", "Write"].map((s) => `(b *batch) ${s}`),
  ];
  const source = methods.map((method) => `func ${method}() {\n}\n`);
  for (const bad of [source.slice(0, -1).join(""), source.join("") + source.at(-1)]) {
    writeFileSync(db, bad);
    assert.throws(instrument, /check instrumentation for b \*batch.Write/);
    assert.equal(readFileSync(db, "utf8"), bad);
    assert.ok(!existsSync(join(work, "overlay.json")));
  }
  writeFileSync(db, source.join(""));
  instrument();
  const result = readFileSync(db, "utf8");
  assert.equal(result.match(/MetisReads\.Add\(1\)/g).length, 2);
  assert.equal(result.match(/MetisWrites\.Add\(1\)/g).length, 7);
  assert.deepEqual(read("overlay.json"), {
    [join(work, "node/finality_cost_test.go")]: join(
      import.meta.dirname,
      "finality_cost_test.go.in",
    ),
  });
});
