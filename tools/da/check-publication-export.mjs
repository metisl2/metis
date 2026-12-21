// Exercise both exporters with a private copy of the log selection. Keep
// authenticated blocks, receipts and Prepared inputs unchanged.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import {
  mkdirSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { compareLogs } from "./publication-events.mjs";

const [run, scenario] = process.argv.slice(2);
assert(["safe", "maximum-recovery"].includes(scenario));
const safe = scenario === "safe";
const root = resolve(run);
const work = mkdtempSync(join(tmpdir(), "publication-export-"));
const evidence = safe ? "publication-evidence-gloas" : "publication-evidence-maximum";
const selection = join(evidence, "publications.json");
const input = JSON.parse(readFileSync(join(root, selection), "utf8"));
const target = JSON.parse(readFileSync(join(root, "recovered.json"))).TargetAcceptedID;
const command = safe
  ? ["tools/da/export-accepted-range.mjs", work]
  : ["tools/da/pack-settlement-fixture.mjs", work, scenario];

function check(name, change, valid = false) {
  const data = structuredClone(input);
  const { Accept, Batches } = data.Ranges.find(({ Accept }) => Accept.topics[1] === target);
  const { Register, Blobs } = Batches[0];
  const first = Blobs.toSorted(compareLogs)[0];
  change({ data, Accept, Register, Blobs, first });
  writeFileSync(join(work, selection), JSON.stringify(data));
  const result = spawnSync(process.execPath, command, { encoding: "utf8" });
  assert.ifError(result.error);
  assert.equal(result.status, valid ? 0 : 1, name + "\n" + result.stderr.slice(-1200));
  if (!valid)
    assert.match(
      result.stderr,
      /AssertionError|invalid publication event|invalid Blob group/,
      name,
    );
  console.log(scenario, name, valid ? "accepted" : "rejected");
}

try {
  mkdirSync(join(work, evidence));
  for (const file of readdirSync(root)) {
    if (
      /^(head\.json|route\.json|source|settlement-deployment|recovered\.json|maximum\.json)$/.test(
        file,
      ) ||
      /\.(inputs\.json|accepted\.json|batch\.json|blobs)$/.test(file)
    )
      symlinkSync(join(root, file), join(work, file));
  }
  for (const file of readdirSync(join(root, evidence)))
    if (file.endsWith(".block.json"))
      symlinkSync(join(root, evidence, file), join(work, evidence, file));
  check(
    "reordered",
    ({ data, Blobs }) => {
      data.Ranges.reverse();
      Blobs.reverse();
    },
    true,
  );
  check("dynamic registration", ({ Register }) => {
    Register.data =
      "0x" +
      (32).toString(16).padStart(64, "0") +
      (256).toString(16).padStart(64, "0") +
      Register.data.slice(2);
  });
  check("two words", ({ first }) => {
    first.data += "1".padStart(64, "0");
  });
  check("wrong group", ({ first }) => {
    first.data = "0x" + (BigInt(first.data) ^ 1n).toString(16).padStart(64, "0");
  });
  check("missing first publication", ({ Blobs, first }) => Blobs.splice(Blobs.indexOf(first), 1));
  check("publication at registration index", ({ Register, first }) => {
    first.logIndex = Register.logIndex;
  });
  for (const key of ["Register", "first", "Accept"])
    check(key + " log index", (logs) => {
      logs[key].logIndex = "0x" + (BigInt(logs[key].logIndex) + 10n).toString(16);
    });
} finally {
  rmSync(work, { recursive: true, force: true });
}
