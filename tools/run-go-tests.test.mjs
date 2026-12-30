import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { runGoTests } from "./run-go-tests.mjs";

// Exercise the real child-process boundary without a Go toolchain in the JS job.
function binDir(t) {
  const dir = mkdtempSync(join(tmpdir(), "metis-go-events-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function fixture(t) {
  const dir = binDir(t);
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
  const flags = ["-race", "-timeout=30m"];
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
  await assert.rejects(run(args, [start, ...passed("TestOne/queue"), end]), /TestOne/);
  await assert.rejects(
    run(["./sample", "TestOne"], [start, ...passed("TestOne"), end], { subtests: ["protected"] }),
    /TestOne\/protected/,
  );
});

test("required results leave the parent filter intact and reject incomplete runs", async (t) => {
  const run = fixture(t);
  const args = ["./sample", "TestOne", "--require-subtest=foo-bar", "--require-subtest=100"];
  const events = (...children) => [
    start,
    event("run", "TestOne"),
    ...children.flatMap((name) => passed("TestOne/" + name)),
    event("pass", "TestOne"),
    end,
  ];
  const result = await run(args, events("foo-bar", "100", "extra"));
  assert.deepEqual(result.args, ["test", "-json", "-count=1", "-run", "^TestOne$", "./sample"]);
  await assert.rejects(run(args, events("foo-bar")), /TestOne\/100/);
  await assert.rejects(run(args, events()), /TestOne\/foo-bar, TestOne\/100/);
  await assert.rejects(run([...args, "TestTwo"], []), /one parent/);
  await assert.rejects(run(["./sample", "TestOne", "--require-subtest="], []), /nonempty/);
  await assert.rejects(
    run(["TestOne", "--require-subtest=100", "--", "one.test"], events("other")),
    /TestOne\/100/,
  );
});

test("required result paths match nested and dotted names literally", async (t) => {
  const run = fixture(t);
  const paths = ["proof/authorization_only/later", "existing_operator.json"];
  const args = ["./sample", "TestOne", ...paths.map((path) => "--require-subtest=" + path)];
  const events = (name) => [
    start,
    event("run", "TestOne"),
    ...passed("TestOne/" + paths[0]),
    ...passed("TestOne/" + name),
    event("pass", "TestOne"),
    end,
  ];
  const { args: goArgs } = await run(args, events(paths[1]));
  assert.equal(goArgs.at(-2), "^TestOne$");
  await assert.rejects(run(args, events("existing_operatorXjson")), /existing_operator\.json/);
  await assert.rejects(run([...args, "--require-subtest=proof//later"], []), /nonempty/);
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
  await assert.rejects(run(["TestSafe", "--", "other.test"], [start, end]), /TestSafe/);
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
  ["failed test", [start, event("run", "TestOne"), event("fail", "TestOne"), end]],
  ["duplicate run", [start, event("run", "TestOne"), ...passed("TestOne"), end]],
  ["second package", [start, ...passed("TestOne"), end, start, end]],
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

test("the queue gate requires the Go subtest and the exact Rust replay", (t) => {
  const dir = binDir(t);
  writeFileSync(
    join(dir, "go"),
    `#!/bin/sh
case "$*" in
  *./rpc) echo "$RPC_EVENTS" ;;
  *./node) echo "$NODE_EVENTS" ;;
  *) exit 2 ;;
esac
`,
    { mode: 0o755 },
  );
  mkdirSync(join(dir, "tools"));
  for (const file of ["run-go-tests.mjs", "nextest.sh", "nextest.version"]) {
    writeFileSync(join(dir, "tools", file), readFileSync(join(import.meta.dirname, file)));
  }
  writeFileSync(
    join(dir, "cargo-nextest"),
    `#!/bin/sh
if test "$*" = "nextest --version"; then echo "cargo-nextest $(cat tools/nextest.version)"; exit; fi
test "$*" = 'nextest run --locked -p metis-execution-stf --lib --no-tests=fail -- --exact queue::maximum_funded_prefix' || exit 2
exit "$RUST_STATUS"
`,
    { mode: 0o755 },
  );
  const parent = "TestArchivedSystemIntervals";
  const queue = parent + "/queue";
  const node = "TestFullOriginQueueAndMinBond";
  function check(child, code = 0, minima = [150, 100]) {
    return spawnSync("bash", [join(import.meta.dirname, "replay/queue.sh")], {
      cwd: dir,
      env: {
        PATH: dir + ":" + process.env.PATH,
        RPC_EVENTS: [start, event("run", parent), ...child, event("pass", parent), end].join("\n"),
        NODE_EVENTS: [
          start,
          event("run", node),
          ...minima.flatMap((amount) => passed(node + "/" + amount)),
          event("pass", node),
          end,
        ].join("\n"),
        RUST_STATUS: String(code),
      },
      encoding: "utf8",
    });
  }
  const ok = check(passed(queue));
  assert.equal(ok.status, 0, ok.stderr);
  assert.equal(check([]).status, 1);
  assert.equal(check([event("run", queue), event("skip", queue)]).status, 1);
  for (const minima of [[150], [100], []]) {
    const result = check(passed(queue), 0, minima);
    assert.equal(result.status, 1);
    assert.match(result.stderr, /TestFullOriginQueueAndMinBond\/(100|150)/);
  }
  assert.equal(check(passed(queue), 4).status, 4);
});
