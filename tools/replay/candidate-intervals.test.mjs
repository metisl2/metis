import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";

test("reader calibration requires every interval even when the parent passes", (t) => {
  const dir = mkdtempSync(join(tmpdir(), "candidate-intervals-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  // A subtest filtered out by go test -skip emits no event at all.
  writeFileSync(join(dir, "go"), '#!/bin/sh\nprintf "%s\\n" "$EVENTS"\n', { mode: 0o755 });
  const cases = ["capacity", "copy", "match", "other", "previous", "short"];
  function run(missing) {
    const parent = "TestReaderInterval";
    const event = (Action, Test) => JSON.stringify({ Package: "candidateprobe", Action, Test });
    const events = [event("start"), event("run", parent)];
    for (const name of cases) {
      if (name === missing) continue;
      const child = parent + "/" + name;
      events.push(event("run", child), event("pass", child));
    }
    events.push(event("pass", parent), event("pass"));
    return spawnSync(process.execPath, [join(import.meta.dirname, "candidate-intervals.mjs")], {
      encoding: "utf8",
      env: { PATH: dir, EVENTS: events.join("\n") },
    });
  }
  const complete = run();
  assert.equal(complete.status, 0, complete.stderr);
  for (const name of cases) {
    const partial = run(name);
    assert.equal(partial.status, 1, name);
    assert.ok(partial.stderr.includes("TestReaderInterval/" + name), partial.stderr);
  }
});
