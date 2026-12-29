import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";

// Run the actual gate and Go event reader without a deployment or toolchains.
// Both plain test drivers can exit successfully when a selected test is absent.
test("custody requires the Rust replay and every selected Go test", (t) => {
  const dir = mkdtempSync(join(tmpdir(), "metis-custody-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  mkdirSync(join(dir, "history"));
  mkdirSync(join(dir, "window"));
  writeFileSync(
    join(dir, "go"),
    `#!/bin/sh
case "$*" in
  *-json*internal/recoveryarchive*) echo "$COMPARE" ;;
  *-json*internal/dabuilder*) echo "$EXPORT" ;;
  *-json*internal/noderun*) echo "$RELEASE" ;;
esac
`,
    { mode: 0o755 },
  );
  function run(missing, skipped) {
    const events = (...tests) =>
      [
        { Action: "start" },
        ...tests
          .filter((name) => name !== missing)
          .flatMap((Test) => [
            { Action: "run", Test },
            { Action: Test === skipped ? "skip" : "pass", Test },
          ]),
        { Action: "pass" },
      ]
        .map((e) => JSON.stringify({ Package: "fixture", ...e }))
        .join("\n");
    return spawnSync(
      "bash",
      [
        "-c",
        `bash() { :; }
jq() { echo fixture; }
node() {
  if [[ $1 == tools/run-go-tests.mjs ]]; then
    shift
    "$NODE" "$RUNNER" "$@"
  fi
}
cargo() {
  if [[ $* == "nextest run "* && $* == *"--run-ignored=only"* &&
        $* == *"--no-tests=fail"* && $* == *"-- --exact custody_batches" &&
        $MISSING == custody_batches ]]; then return 4; fi
}
source "$GATE" .
`,
      ],
      {
        cwd: dir,
        encoding: "utf8",
        env: {
          PATH: dir + ":" + process.env.PATH,
          NODE: process.execPath,
          RUNNER: join(import.meta.dirname, "../run-go-tests.mjs"),
          GATE: join(import.meta.dirname, "custody.sh"),
          MISSING: missing ?? "",
          COMPARE: events("TestCrossAcceptedComparison"),
          EXPORT: events("TestInvalidCandidateExport"),
          RELEASE: events("TestInvalidCandidateReleaseWindow", "TestInvalidCandidateNativeWitness"),
        },
      },
    );
  }
  const ok = run();
  assert.equal(ok.status, 0, ok.stderr);
  for (const name of [
    "TestCrossAcceptedComparison",
    "TestInvalidCandidateExport",
    "TestInvalidCandidateReleaseWindow",
    "TestInvalidCandidateNativeWitness",
  ]) {
    const result = run(name);
    assert.equal(result.status, 1, result.stderr);
    assert.ok(result.stderr.includes(name), result.stderr);
  }
  const skipped = run(undefined, "TestInvalidCandidateNativeWitness");
  assert.equal(skipped.status, 1, skipped.stderr);
  assert.match(skipped.stderr, /TestInvalidCandidateNativeWitness: skip/);
  assert.equal(run("custody_batches").status, 4);
});
