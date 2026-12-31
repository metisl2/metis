// The Replay job has the real Go toolchain and the archived intervals.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { test } from "node:test";

for (const omitted of [
  ["state-block-interval"],
  ["wallet-interval", "full-block-interval", "state-block-interval"],
]) {
  test("witness gate rejects filtered intervals: " + omitted.join(", "), () => {
    const parent = "TestArchivedWitnessRPC";
    // Go silently omits filtered subtests from the event stream.
    const skip = "-skip=^" + parent + "$/^(" + omitted.join("|") + ")$";
    const result = spawnSync("bash", ["tools/replay/witness.sh"], {
      env: { ...process.env, GOFLAGS: skip },
      encoding: "utf8",
    });
    assert.equal(result.status, 1, result.stderr);
    for (const name of omitted)
      assert.ok(result.stderr.includes(parent + "/" + name), result.stderr);
  });
}
