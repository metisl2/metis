// Use the Snapshot gate's real checkpoint registrations and EIP-1186 proofs.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import {
  cpSync,
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";

const archive = process.env.METIS_ACCEPTED_ARCHIVE;
function reject(dir, skip, diagnostic) {
  const result = spawnSync("bash", ["tools/da/check-accepted.sh", dir], {
    env: { ...process.env, GOFLAGS: "-skip=^TestAcceptedEvidenceIdentity$/" + skip },
    encoding: "utf8",
  });
  assert.equal(result.status, 1, result.stdout + result.stderr);
  assert.match(result.stderr, diagnostic);
}

test("Accepted requires each identity check even if Go emits no skip event", () => {
  reject(
    archive,
    "^checkpoint$",
    /Missing Go test results .*TestAcceptedEvidenceIdentity\/checkpoint/,
  );
  reject(archive, ".+", /Missing Go test results .*TestAcceptedEvidenceIdentity\/valid/);
});

test("filtering repeated names cannot hide a corrupt second Accepted proof", (t) => {
  const dir = mkdtempSync(join(tmpdir(), "accepted-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  mkdirSync(join(dir, "source"));
  for (const name of ["route.json", "source/authority.json", "accepted-finality"]) {
    cpSync(join(archive, name), join(dir, name), { recursive: true });
  }
  const proofs = join(dir, "accepted-finality");
  const files = readdirSync(proofs)
    .filter((file) => file.endsWith(".evidence.json"))
    .sort();
  assert.ok(files.length >= 2);
  // Keep the JSON readable so the positive VerifyAccepted check must detect the change.
  const file = join(proofs, files[1]);
  const proof = parseProtocolJSON(readFileSync(file));
  proof.Height++;
  writeFileSync(file, stringifyProtocolJSON(proof));
  reject(dir, ".+#01$", /TestAcceptedEvidenceIdentity\/valid: fail/);
});
