import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import test from "node:test";

for (const approval of ["", "approval.json"]) {
  test(`finalized replay build ${approval ? "with" : "without"} development approval`, () => {
    // Stop at the build boundary. Bash 3.2 treats an empty array as unset
    // under nounset, so exercise the actual script with the system shell.
    const args = execFileSync(
      "/bin/bash",
      [
        "-c",
        `jq() { echo fixture; }
         node() { echo checkpoint; }
         go() { printf '%s\\n' "$@"; exit 0; }
         source tools/da/replay-finalized.sh "test run" next destination`,
      ],
      {
        cwd: new URL("../../", import.meta.url),
        env: {
          ...process.env,
          METIS_DA_ARCHIVE_CONFIG: "archive.json",
          METIS_RECOVERY_APPROVAL: approval,
        },
        encoding: "utf8",
      },
    );
    assert.deepEqual(args.trimEnd().split("\n"), [
      "build",
      "-o",
      "test run/",
      ...(approval ? ["-tags", "metis_dev_recovery"] : []),
      "./cmd/metis-node",
      "./cmd/metis-da",
    ]);
  });
}
