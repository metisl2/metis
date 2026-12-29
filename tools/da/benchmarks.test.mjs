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
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { decimal } from "./benchmark-stats.mjs";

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
});

test("recovery pairs every sample and checks archive reads before taking medians", (t) => {
  const dir = workdir(t);
  const summarize = () => run("benchrecovery/summarize.mjs", [dir, "3", "5000", "3"]);
  for (const variant of ["old", "current"]) {
    const lines = ["goos: linux"];
    for (const cpu of [10, 1.125, 0.1]) {
      for (const n of [1, 9, 128, 129, 133]) {
        const gets = variant === "old" ? n + 1 : n;
        const bytes = n * 131072 + (variant === "old" ? 320 : 0);
        lines.push(`BenchmarkDARecovery/${n}/coverage 5000 55 ns/op ${cpu} CPU-us/op`);
        lines.push(
          `BenchmarkDARecovery/${n}/archive 3 ${cpu} CPU-us/op ${bytes} S3-B/op ${gets} S3-GET/op`,
        );
      }
    }
    writeFileSync(join(dir, `${variant}.txt`), lines.join("\n"));
  }
  const output = summarize().trimEnd().split("\n");
  assert.equal(output.length, 11);
  assert.equal(output[1], "1\tcoverage\t1.12\t1.12\t-\t-\t-\t-");
  assert.equal(output.at(-1), "133\tarchive\t1.12\t1.12\t134\t133\t17432896\t17432576");
  const old = join(dir, "old.txt");
  const raw = readFileSync(old, "utf8");
  for (const bad of [
    raw.replace(/BenchmarkDARecovery\/1\/coverage.*\n/, ""),
    raw.replace("5000", "4999"),
    raw.replace("10 CPU-us/op", "-1 CPU-us/op"),
    raw.replace("2 S3-GET", "1 S3-GET"),
    raw.replace("131392 S3-B", "131072 S3-B"),
  ]) {
    writeFileSync(old, bad);
    assert.throws(summarize, /BenchmarkDARecovery\/1\//);
  }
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

test("codec compilation cleans up only sources created by this invocation", (t) => {
  const root = workdir(t);
  const go = join(root, "da");
  const rust = join(root, "crates/da-blob/tests");
  mkdirSync(go);
  mkdirSync(rust, { recursive: true });
  writeFileSync(
    join(root, "go"),
    `#!/bin/sh
test -s da/measurement_test.go && test -s da/measurement_adapter_test.go &&
  test -s crates/da-blob/tests/measurement.rs && echo "compile failed" >&2
exit 1
`,
    { mode: 0o755 },
  );
  const compile = (out) =>
    run("benchcodec/run.mjs", [root, root, join(root, out)], {
      env: { ...process.env, PATH: root },
    });
  assert.throws(() => compile("failure"), /compile failed/);
  for (const file of ["measurement_test.go", "measurement_adapter_test.go"]) {
    assert.ok(!existsSync(join(go, file)));
  }
  assert.ok(!existsSync(join(rust, "measurement.rs")));
  const existing = join(go, "measurement_adapter_test.go");
  writeFileSync(existing, "local changes");
  assert.throws(() => compile("collision"), /EEXIST/);
  assert.equal(readFileSync(existing, "utf8"), "local changes");
  assert.ok(!existsSync(join(go, "measurement_test.go")));
});

test("codec totals pair five rounds, retain peak heap and check native and projected folds", (t) => {
  const root = workdir(t);
  const report = () => run("benchcodec/report.mjs", [root]);
  const samples = { a: [100, 100, 1, 1, 1], b: [1, 1, 100, 100, 1] };
  const modes = ["fixed", "builder", "plain"];
  for (const variant of ["old", "new"]) {
    const dir = join(root, variant);
    mkdirSync(dir);
    const rust = ["sample,round,fullNs,frameNs"];
    const heights = [
      "sample,mode,batch,segment,height,delivered,wire,canonical,recordPermutations",
    ];
    for (const sample of Object.keys(samples)) {
      writeFileSync(join(dir, `${sample}.semantic`), sample);
      const projected = sample === "b" && variant === "new";
      const fold = Buffer.alloc(4 + 2 * 96);
      if (projected) fold[4] = 1;
      if (projected) fold[100] = 2;
      for (const mode of modes) {
        const wire = variant === "old" ? 400 : 100;
        heights.push(`${sample},${mode},1,1,1,100,${wire},${projected ? "300,3" : "400,4"}`);
        heights.push(`${sample},${mode},1,2,2,0,${wire},400,4`);
        const base = join(dir, `${sample}-${mode}-0`);
        writeFileSync(`${base}.fold`, fold);
        const Manifest = {
          startHeight: 1,
          endHeight: 2,
          replayCommitment: "0x" + (projected ? "02" : "00") + "00".repeat(31),
          authListCommitment: "0x" + "00".repeat(32),
          lastBlockId: "0x" + "00".repeat(32),
        };
        writeFileSync(`${base}.json`, JSON.stringify({ Manifest }));
      }
    }
    for (let i = 0; i < 5; i++) {
      const rows = [
        "sample,mode,start,end,L,Q,R,ssz,blobs,tx,tail,groups,nonzero,segments,permutations,collectNs,waitNs,recoverNs,heapInUse",
      ];
      for (const [sample, values] of Object.entries(samples)) {
        const projected = sample === "b" && variant === "new";
        for (const mode of modes) {
          rows.push(
            `${sample},${mode},1,2,100,101,816,${projected ? 700 : 800},1,1,10,1,1,1:0:90:90;1:0:90:90,${projected ? 7 : 8},${values[i]},1,3,${sample === "a" ? 7 : 10}`,
          );
          rust.push(`${sample}-${mode}-0,${i + 1},${i + 1},1`);
        }
      }
      writeFileSync(join(dir, `go-${i + 1}.csv`), rows.join("\n"));
    }
    writeFileSync(join(dir, "rust.csv"), rust.join("\n"));
    writeFileSync(join(dir, "heights.csv"), heights.join("\n"));
  }
  const [header, ...rows] = report()
    .trimEnd()
    .split("\n")
    .map((line) => line.split(","));
  const totals = rows.filter((row) => row[1] === "total");
  assert.equal(totals.length, 6);
  for (const row of totals) {
    assert.equal(row[header.indexOf("collectNs")], "101");
    assert.equal(row[header.indexOf("heapInUse")], "10");
    assert.equal(row[header.indexOf("rustfullNs")], "6");
    assert.equal(row[header.indexOf("max_rustfullNs")], "10");
  }
  const file = join(root, "new/b-fixed-0.fold");
  const original = readFileSync(file);
  for (const offset of [0, 4, 5, 36, 68, 100]) {
    const changed = Buffer.from(original);
    changed[offset] ^= 1;
    writeFileSync(file, changed);
    assert.throws(report, /b-fixed-/);
  }
  writeFileSync(file, original);
  // Keep all modes identical and the terminal Manifest intact. Only the
  // cross-version comparison can reject these changes at the first height.
  for (const [sample, offset] of [
    ["a", 4], // Replay must agree before projection.
    ["b", 4], // Replay must differ from the first projection.
    ["b", 36], // Auth and BlockID must always agree.
    ["b", 68],
  ]) {
    const paths = modes.map((mode) => join(root, `new/${sample}-${mode}-0.fold`));
    const saved = readFileSync(paths[0]);
    const changed = Buffer.from(saved);
    changed[offset] ^= 1;
    for (const path of paths) writeFileSync(path, changed);
    assert.throws(report, new RegExp(`${sample}-fixed-1\\b`));
    for (const path of paths) writeFileSync(path, saved);
  }
  writeFileSync(join(root, "new/b.semantic"), "changed");
  assert.throws(report, /b\.semantic/);
  for (const variant of ["old", "new"]) rmSync(join(root, variant, "b.semantic"));
  assert.throws(report, /b\.semantic/);
  writeFileSync(join(root, "old/b.semantic"), "b");
  writeFileSync(join(root, "new/b.semantic"), "b");
  const rust = join(root, "new/rust.csv");
  const raw = readFileSync(rust, "utf8");
  writeFileSync(rust, raw.replace(/,[^,\n]+$/gm, ""));
  assert.throws(report, /frameNs/);
  writeFileSync(rust, raw);
  const files = [rust, ...[1, 2, 3, 4, 5].map((i) => join(root, `new/go-${i}.csv`))];
  const contents = files.map((path) => readFileSync(path, "utf8"));
  for (const [i, path] of files.entries()) {
    writeFileSync(path, contents[i].replace(/^a[-,]builder.*\n/gm, ""));
  }
  assert.throws(report, /a-builder/);
  for (const [i, path] of files.entries()) writeFileSync(path, contents[i]);
  rmSync(join(root, "old/go-3.csv"));
  assert.throws(report, /go-3\.csv/);
});
