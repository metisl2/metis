import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { runGoTests } from "./run-go-tests.mjs";

// Exercise the real child-process boundary without a Go toolchain in the JS job.
function fixture(t) {
  const dir = mkdtempSync(join(tmpdir(), "metis-go-events-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const argv = join(dir, "args");
  writeFileSync(
    join(dir, "go"),
    `#!/bin/sh
printf '%s\\n' "$@" > "$ARGV"
printf '%s\\n' "$EVENTS"
exit "$STATUS"
`,
    { mode: 0o755 },
  );
  return async (args, events, { code = 0, subtests } = {}) => {
    const output = [];
    await runGoTests(args, {
      env: { PATH: dir, ARGV: argv, EVENTS: events.join("\n"), STATUS: String(code) },
      subtests,
      write: (s) => output.push(s),
    });
    return { args: readFileSync(argv, "utf8").trimEnd().split("\n"), output };
  };
}

const event = (Action, Test, Output) => JSON.stringify({ Action, Package: "sample", Test, Output });
const start = event("start");
const end = event("pass");
const passed = (name) => [event("run", name), event("pass", name)];

test("select exact names, forward flags and stream test output", async (t) => {
  const run = fixture(t);
  const flags = ["-tags=metis_dev_recovery", "-race", "-timeout=30m"];
  const result = await run(
    ["./sample", ...flags, "TestOne", "TestTwo"],
    [
      start,
      event("run", "TestOne"),
      event("output", "TestOne", "one\n"),
      ...passed("TestTwo"),
      event("pass", "TestOne"),
      end,
    ],
  );
  assert.deepEqual(result.args, [
    "test",
    "-json",
    "-count=1",
    ...flags,
    "-run",
    "^(TestOne|TestTwo)$",
    "./sample",
  ]);
  assert.deepEqual(result.output, ["one\n"]);
});

test("a selected subtest must pass along with its parent", async (t) => {
  const run = fixture(t);
  const args = ["./sample", "TestOne/queue"];
  const result = await run(args, [
    start,
    event("run", "TestOne"),
    ...passed("TestOne/queue"),
    event("pass", "TestOne"),
    end,
  ]);
  assert.equal(result.args.at(-2), "^TestOne$/^queue$");
  await assert.rejects(run(args, [start, ...passed("TestOne"), end]), /TestOne\/queue/);
  await assert.rejects(
    run(["./sample", "TestOne"], [start, ...passed("TestOne"), end], { subtests: ["protected"] }),
    /TestOne\/protected/,
  );
});

test("each precompiled command must pass independently, even for the same test", async (t) => {
  const run = fixture(t);
  const args = ["TestSafe", "--", "safe.test", "-test.timeout=60s"];
  const result = await run(args, [start, ...passed("TestSafe"), end]);
  assert.deepEqual(result.args, [
    "tool",
    "test2json",
    "-p",
    "safe.test",
    "safe.test",
    "-test.timeout=60s",
    "-test.v=test2json",
    "-test.count=1",
    "-test.run=^TestSafe$",
  ]);
  await assert.rejects(run(["TestSafe", "--", "unapproved.test"], [start, end]), /TestSafe/);
});

for (const [label, events] of [
  ["skip", [start, event("run", "TestOne"), event("skip", "TestOne"), end]],
  [
    "skipped child with a passing parent",
    [
      start,
      event("run", "TestOne"),
      event("run", "TestOne/child"),
      event("skip", "TestOne/child"),
      event("pass", "TestOne"),
      end,
    ],
  ],
  ["no matches", [start, end]],
  ["name prefix", [start, ...passed("TestOneMore"), end]],
  ["subtest only", [start, ...passed("TestOne/child"), end]],
  ["output only", [start, event("output", "TestOne", "--- PASS: TestOne (0.1s)\n"), end]],
  ["missing run", [start, event("pass", "TestOne"), end]],
  ["missing test result", [start, event("run", "TestOne"), end]],
  [
    "unfinished child",
    [start, event("run", "TestOne"), event("run", "TestOne/child"), event("pass", "TestOne"), end],
  ],
  ["missing package start", [...passed("TestOne"), end]],
  ["missing package result", [start, ...passed("TestOne")]],
  [
    "unrelated package result",
    [start, ...passed("TestOne"), JSON.stringify({ Action: "pass", Package: "other" })],
  ],
  ["failed package", [start, ...passed("TestOne"), event("fail")]],
  ["incomplete JSON", [start, ...passed("TestOne"), '{"Action":']],
]) {
  test("reject " + label, async (t) => {
    await assert.rejects(fixture(t)(["./sample", "TestOne"], events));
  });
}

test("reject partial success and nonzero exit after passing events", async (t) => {
  const run = fixture(t);
  const events = [start, ...passed("TestOne"), end];
  await assert.rejects(run(["./sample", "TestOne", "TestTwo"], events), /TestTwo/);
  await assert.rejects(run(["./sample", "TestOne"], events, { code: 7 }), /exited with 7/);
});
