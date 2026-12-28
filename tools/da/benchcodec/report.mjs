// Check paired runs before emitting per-Batch and per-workload measurements.
import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { median } from "../benchmark-stats.mjs";

assert.equal(process.argv.length, 3, "usage: report.mjs OUTPUT");
const root = process.argv[2];
const old = join(root, "old");
const current = join(root, "new");
const rounds = 5;
const modes = ["fixed", "builder", "plain"];
const fixed =
  "sample mode start end L Q R ssz blobs tx tail groups nonzero segments permutations".split(" ");
const maxTimingFields = ["collectNs", "waitNs", "recoverNs", "rustfullNs"];
const foldStepBytes = 3 * 32; // Replay, Auth and BlockID

// Both measurement drivers write unquoted labels, integers and colon/semicolon extents.
function rows(path) {
  const [header, ...lines] = readFileSync(path, "utf8").trimEnd().split(/\r?\n/);
  const fields = header.split(",");
  assert.ok(lines.length && new Set(fields).size === fields.length, path);
  return lines.map((line) => {
    const values = line.split(",");
    assert.equal(values.length, fields.length, path);
    return Object.fromEntries(
      fields.map((field, i) => {
        const value = values[i];
        if (["sample", "mode", "segments"].includes(field)) return [field, value];
        assert.ok(/^\d+$/.test(value) && Number.isSafeInteger(Number(value)), `${path}: ${field}`);
        return [field, Number(value)];
      }),
    );
  });
}

function load(dir, columns) {
  const rust = new Map();
  for (const row of rows(join(dir, "rust.csv"))) {
    const key = `${row.sample}:${row.round}`;
    assert.ok(!rust.has(key), `duplicate Rust sample ${key}`);
    rust.set(key, row);
  }
  const batches = new Map();
  for (let round = 1; round <= rounds; round++) {
    const trial = rows(join(dir, `go-${round}.csv`));
    for (const row of trial) {
      const name = `${row.sample}-${row.mode}-${row.start - 1}`;
      const key = `${name}:${round}`;
      const match = rust.get(key);
      assert.ok(match, `missing Rust sample or duplicate Go sample ${key}`);
      rust.delete(key);
      for (const [field, value] of Object.entries(match)) {
        if (field.endsWith("Ns")) row[`rust${field}`] = value;
      }
      row.heights = row.end - row.start + 1;
      assert.ok(row.heights > 0, name);
      if (round === 1) batches.set(name, []);
      const series = batches.get(name);
      assert.equal(series?.length, round - 1, key);
      if (!columns) {
        columns = Object.keys(row);
        for (const field of [...fixed, ...maxTimingFields, "heapInUse"])
          assert.ok(Object.hasOwn(row, field), `${key}: ${field}`);
      } else {
        assert.deepEqual(Object.keys(row), columns);
      }
      if (series.length) {
        for (const field of fixed) assert.equal(row[field], series[0][field], `${key}: ${field}`);
      }
      series.push(row);
    }
    assert.equal(trial.length, batches.size, `incomplete round ${round} in ${dir}`);
  }
  assert.equal(rust.size, 0, `unpaired Rust samples in ${dir}`);
  return { batches, columns };
}

function heights(dir) {
  const projection = new Map();
  for (const row of rows(join(dir, "heights.csv"))) {
    const { sample, mode, height, wire, canonical, recordPermutations } = row;
    const key = `${sample}-${mode}-${height}`;
    assert.ok(!projection.has(key), key);
    assert.ok(dir === old ? wire === canonical : wire <= canonical - 177, key);
    assert.equal(recordPermutations, Math.floor((44 + canonical) / 136) + 1, key);
    projection.set(key, row);
  }
  for (const { sample, height } of projection.values()) {
    for (const mode of modes) {
      const key = `${sample}-${mode}-${height}`;
      assert.ok(projection.has(key), `missing height ${key} in ${dir}`);
    }
  }
  return projection;
}

const before = heights(old);
const after = heights(current);
const files = new Set(Array.from(before.values(), ({ sample }) => `${sample}.semantic`));
for (const dir of [old, current]) {
  assert.deepEqual(new Set(readdirSync(dir).filter((name) => name.endsWith(".semantic"))), files);
}
for (const name of files) {
  const native = readFileSync(join(old, name));
  assert.ok(native.length && native.equals(readFileSync(join(current, name))), name);
}

assert.equal(before.size, after.size);
const projected = new Set();
for (const [key, { delivered, canonical }] of before) {
  const other = after.get(key);
  assert.ok(other, `missing height ${key} in ${current}`);
  assert.equal(other.delivered, delivered, key);
  const removed = canonical - other.canonical;
  assert.ok(removed >= 0 && removed <= delivered, key);
  if (removed) {
    assert.equal((delivered - removed) % 74, 0, key);
    projected.add(key);
  }
}

const { batches: oldBatches, columns } = load(old);
const { batches: newBatches } = load(current, columns);

// Batch boundaries can move between builds. Check each build against its own
// height table and Manifest, and compare every step for equal ranges across modes.
function checkBatches(dir, batches, projection) {
  const pending = new Set(projection.keys());
  const ranges = new Map();
  const folds = new Map();
  for (const [name, [row]] of batches) {
    assert.ok(modes.includes(row.mode), name);
    let ssz = 0;
    let permutations = 0;
    for (let h = row.start; h <= row.end; h++) {
      const key = `${row.sample}-${row.mode}-${h}`;
      assert.ok(pending.delete(key), `missing or repeated height ${key}`);
      const height = projection.get(key);
      assert.equal(height.batch, row.start, key);
      ssz += height.canonical;
      permutations += height.recordPermutations;
    }
    assert.equal(row.ssz, ssz, name);
    assert.equal(row.permutations, permutations, name);

    const { Manifest: manifest } = JSON.parse(readFileSync(join(dir, `${name}.json`)));
    assert.equal(manifest.startHeight, row.start, name);
    assert.equal(manifest.endHeight, row.end, name);
    const fold = readFileSync(join(dir, `${name}.fold`));
    assert.ok(fold.length >= 4 + foldStepBytes * row.heights, name);
    const last = fold.subarray(-foldStepBytes);
    for (const [i, field] of ["replayCommitment", "authListCommitment", "lastBlockId"].entries()) {
      assert.equal(
        `0x${last.toString("hex", i * 32, (i + 1) * 32)}`,
        manifest[field],
        `${name}: ${field}`,
      );
    }
    const range = `${row.sample}:${row.start}:${row.end}`;
    const prior = ranges.get(range);
    if (prior) assert.ok(fold.equals(folds.get(prior)), `${prior} and ${name} folds differ`);
    ranges.set(range, name);
    folds.set(name, fold);
  }
  assert.equal(pending.size, 0, `unmeasured height ${pending.values().next().value} in ${dir}`);
  return folds;
}

// Only the replay commitment changes, from the first projected candidate onward.
function checkFold(name, row, a, b) {
  const prefix = a.length - foldStepBytes * row.heights;
  assert.equal(a.length, b.length, name);
  assert.ok(a.subarray(0, prefix).equals(b.subarray(0, prefix)), name);
  let changed = false;
  for (let i = 0; i < row.heights; i++) {
    const key = `${row.sample}-${row.mode}-${row.start + i}`;
    changed ||= projected.has(key);
    const at = prefix + foldStepBytes * i;
    assert.equal(a.subarray(at, at + 32).equals(b.subarray(at, at + 32)), !changed, key);
    assert.ok(
      a.subarray(at + 32, at + foldStepBytes).equals(b.subarray(at + 32, at + foldStepBytes)),
      key,
    );
  }
}

const oldFolds = checkBatches(old, oldBatches, before);
const newFolds = checkBatches(current, newBatches, after);
for (const [name, [a]] of oldBatches) {
  const b = newBatches.get(name)?.[0];
  if (b?.end === a.end) checkFold(name, a, oldFolds.get(name), newFolds.get(name));
  if (a.mode === "fixed") {
    assert.equal(a.end, b?.end, name);
    assert.equal(a.R, b.R, name);
    assert.equal(a.segments.split(";").length, a.heights, name);
    assert.equal(b.segments.split(";").length, a.heights, name);
    assert.ok(a.permutations >= b.permutations, name);
  }
}

const metrics = columns.filter((k) => !fixed.includes(k));
console.log(["codec", ...fixed, ...metrics, ...maxTimingFields.map((k) => `max_${k}`)].join(","));
for (const [label, batches] of [
  ["old", oldBatches],
  ["new", newBatches],
]) {
  function emit(series) {
    const values = (k) => series.map((row) => row[k]);
    const row = [
      label,
      ...fixed.map((k) => series[0][k]),
      ...metrics.map((k) => median(values(k))),
      ...maxTimingFields.map((k) => Math.max(...values(k))),
    ];
    console.log(row.join(","));
  }
  for (const series of batches.values()) emit(series);
  for (const mode of modes) {
    const members = [...batches.values()].filter(
      ([row]) => row.mode === mode && !["boundary", "duplicate"].includes(row.sample),
    );
    assert.ok(members.length, `missing ${label} ${mode} measurements`);
    // Sum each paired round before taking medians. Heap usage is a peak.
    const totals = Array.from({ length: rounds }, (_, i) => {
      const total = { mode, sample: "total", start: "", end: "", segments: "" };
      for (const k of [...fixed, ...metrics]) {
        if (Object.hasOwn(total, k)) continue;
        const values = members.map((series) => series[i][k]);
        total[k] = k === "heapInUse" ? Math.max(...values) : values.reduce((a, b) => a + b);
      }
      return total;
    });
    emit(totals);
  }
}
