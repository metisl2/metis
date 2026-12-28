// Measure two checkouts with the same drivers and current signed history.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  closeSync,
  copyFileSync,
  mkdirSync,
  openSync,
  readFileSync,
  unlinkSync,
  writeFileSync,
} from "node:fs";
import { devNull } from "node:os";
import { join, resolve } from "node:path";

const here = import.meta.dirname;
const lines = (path) => readFileSync(path, "utf8").trimEnd().split("\n");

function withSources(root, adapter, language, compile) {
  const created = [];
  try {
    for (const [lang, file, ...templates] of [
      ["go", "da/measurement_test.go", "measurement_test.go.in"],
      ["go", "da/measurement_adapter_test.go", `${adapter}.go.in`],
      ["rust", "crates/da-blob/tests/measurement.rs", "measurement.rs.in", `${adapter}.rs.in`],
    ]) {
      if (language && language !== lang) continue;
      const path = join(root, file);
      const fd = openSync(path, "wx");
      created.push(path);
      try {
        for (const template of templates) writeFileSync(fd, readFileSync(join(here, template)));
      } finally {
        closeSync(fd);
      }
    }
    compile();
  } finally {
    for (const path of created) unlinkSync(path);
  }
}

function check(language) {
  const root = resolve(here, "../../..");
  const command =
    language === "go"
      ? ["go", "test", "-c", "-o", devNull, "./da"]
      : ["cargo", "test", "--locked", "-p", "metis-da-blob", "--test", "measurement", "--no-run"];
  withSources(root, "current", language, () => {
    execFileSync(command[0], command.slice(1), { cwd: root, stdio: "inherit" });
  });
}

function build(root, dest, adapter, vectors) {
  mkdirSync(dest);
  withSources(root, adapter, null, () => {
    const options = { cwd: root, stdio: "inherit" };
    execFileSync("go", ["test", "-c", "-o", join(dest, "go.test"), "./da"], options);
    execFileSync(
      "go",
      [
        "test",
        "-c",
        "-covermode=count",
        "-coverpkg=./protocol,./da",
        "-o",
        join(dest, "counts.test"),
        "./da",
      ],
      options,
    );
    // Both checkouts have the same crate versions. Keep their build artifacts separate.
    const messages = execFileSync(
      "cargo",
      [
        "test",
        "--release",
        "--locked",
        "-p",
        "metis-da-blob",
        "--target-dir",
        join(root, "target"),
        "--test",
        "measurement",
        "--no-run",
        "--message-format=json-render-diagnostics",
      ],
      {
        cwd: root,
        stdio: ["ignore", "pipe", "inherit"],
        encoding: "utf8",
        maxBuffer: 16 * 1024 * 1024,
      },
    );
    const binaries = messages
      .trimEnd()
      .split("\n")
      .map((line) => JSON.parse(line))
      .filter((m) => m.executable && m.target.name === "measurement");
    assert.equal(binaries.length, 1, "expected one Cargo measurement executable");
    copyFileSync(binaries[0].executable, join(dest, "rust.test"));
    copyFileSync(join(vectors, "da/settlement-config.json"), join(dest, "settlement-config.json"));
  });
}

function checkIdle(label, root, profile) {
  const source = lines(join(root, "da/segments.go"));
  const counts = lines(profile);
  for (const [method, expected] of [
    ["append", 5],
    ["seal", 1],
  ]) {
    const signature = new RegExp(`^func \\(\\w+ \\*segmentEncoder\\) ${method}\\(`);
    const matches = source.flatMap((line, i) => (signature.test(line) ? [i + 2] : []));
    assert.equal(matches.length, 1, method);
    const entries = counts.filter((line) => line.includes(`/da/segments.go:${matches[0]}.`));
    assert.equal(entries.length, 1, method);
    const count = Number(entries[0].split(/\s+/).at(-1));
    assert.equal(count, expected, `${label} ${method}`);
    console.log(label, method, count);
  }
}

function measure(old, current, output) {
  const vectors = join(current, "spec/testvectors");
  mkdirSync(output, { recursive: true });
  build(old, join(output, "old"), "legacy", vectors);
  build(current, join(output, "new"), "current", vectors);
  for (const [name, binary, ...args] of [
    ["go", "go", "-test.run=^TestMeasureCodec$", "-test.count=6", "-test.v"],
    ["rust", "rust", "--exact", "measure_codec"],
    ["counts", "counts", "-test.run=^TestRecoveryWork$", "-test.v"],
    ["idle", "counts", "-test.run=^TestCollectionPolls$", "-test.v"],
    ["compression", "go", "-test.run=^TestRecompression$", "-test.count=6", "-test.v"],
  ]) {
    for (const [label, root] of [
      ["old", old],
      ["new", current],
    ]) {
      const dest = join(output, label);
      const profile = join(dest, name === "idle" ? "idle.out" : "calls.out");
      const flags = binary === "counts" ? [`-test.coverprofile=${profile}`] : [];
      const log = openSync(join(dest, `${name}.log`), "w");
      try {
        execFileSync(
          "/usr/bin/time",
          [
            process.platform === "darwin" ? "-l" : "-v",
            join(dest, `${binary}.test`),
            ...args,
            ...flags,
          ],
          {
            cwd: join(root, "da"),
            stdio: ["ignore", log, log],
            env: { ...process.env, OUTPUT: dest, VECTORS: vectors },
          },
        );
      } finally {
        closeSync(log);
      }
      if (name === "go") copyFileSync(join(dest, "go-5.csv"), join(dest, "measure.csv"));
      if (name === "idle") checkIdle(label, root, profile);
    }
  }
}

const args = process.argv.slice(2);
if (args[0] === "--check") {
  assert.ok(
    args.length === 2 && ["go", "rust"].includes(args[1]),
    "usage: run.mjs --check {go,rust}",
  );
  check(args[1]);
} else {
  assert.equal(args.length, 3, "usage: run.mjs OLD CURRENT OUTPUT");
  measure(...args.map((path) => resolve(path)));
}
