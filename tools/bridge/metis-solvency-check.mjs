// Assert the runtime accounting transitions of the fresh funded METIS fixture.
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { execFileSync } from "node:child_process";
import { encodeAbiParameters, keccak256, parseAbiParameters } from "viem";
const [work, rpc] = process.argv.slice(2);
const archive = process.env.METIS_SOLVENCY_ARCHIVE;
for (const [range, em, me] of [
  ["asset-enabled", 0n, 0n],
  ["asset-minted", 271n, 0n],
  ["asset-return", 271n, 4694n],
  ["asset-refunded", 0n, 0n],
]) {
  const result = JSON.parse(
    execFileSync("node", ["tools/bridge/metis-solvency.mjs", work, rpc, range, archive]),
  );
  assert.equal(BigInt(result.pendingEMWei), em);
  assert.equal(BigInt(result.pendingMEWei), me);
  assert.equal(BigInt(result.marginWei), 0n);
  if (range === "asset-minted")
    assert(
      result.messages.some(
        (m) => m.status === "disabled" && m.direction === 0 && m.amount === "271",
      ),
    );
  if (range === "asset-return")
    assert(result.messages.some((m) => m.status === "unpaid-refund" && m.amount === "271"));
  if (range === "asset-refunded")
    for (const amount of ["271", "127"])
      assert(result.messages.some((m) => m.status === "paid" && m.amount === amount));
}

const range = "asset-return";
const material = range + ".solvency-openings.json",
  envelopes = range + ".solvency-envelopes.json";
const load = (p) => JSON.parse(readFileSync(join(work, p)));
const original = load(material);
const report = load(range + ".solvency.json");
const scratch = mkdtempSync(join(tmpdir(), "solvency-negative-"));
try {
  for (const name of [
    "bridge.json",
    "route.json",
    "source",
    "accepted-finality",
    range + ".accepted.json",
    range + ".solvency.json",
  ])
    symlinkSync(join(work, name), join(scratch, name));
  const check = (checkpoint = report.checkpoint) =>
    execFileSync(
      "node",
      ["tools/bridge/metis-solvency.mjs", scratch, "--offline", range, archive, checkpoint],
      { stdio: ["ignore", "pipe", "pipe"] },
    );
  writeFileSync(join(scratch, material), JSON.stringify(original));
  const rows = load(envelopes);
  assert.throws(
    () => check(load("asset-enabled.solvency.json").checkpoint),
    /independently registered checkpoint required/,
  );
  writeFileSync(join(scratch, envelopes), JSON.stringify([rows[0].slice(0, -1), rows[1]]));
  assert.throws(check, /source history incomplete/);
  writeFileSync(join(scratch, envelopes), JSON.stringify(rows));
  const dispatcher = load("bridge.json").l1Dispatcher;
  const entry = Object.entries(original.L1).find(
    ([a]) => a.toLowerCase() === dispatcher.toLowerCase(),
  )[1];
  assert.deepEqual(JSON.parse(check()), report);
  const inbound = report.messages.find((m) => m.direction === 0 && m.status === "unpaid-refund");
  const outbound = report.messages.find((m) => m.direction === 1 && m.status === "disabled");
  const layout = JSON.parse(
    readFileSync("contracts/out/L1BridgeDispatcher.sol/L1BridgeDispatcher.json"),
  ).storageLayout.storage;
  const paid = keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,uint256"), [
      inbound.messageID,
      BigInt(layout.find((field) => field.label === "refundPaid").slot),
    ]),
  );
  const outcome = keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,uint256"), [outbound.messageID, 0n]),
  );
  const proofs = entry.storageProof;
  for (const key of [paid, outcome]) {
    entry.storageProof = proofs.filter((proof) => proof.key !== key);
    assert.equal(entry.storageProof.length, proofs.length - 1);
    writeFileSync(join(scratch, material), JSON.stringify(original));
    assert.throws(check, /missing Ethereum storage proof/);
  }
} finally {
  rmSync(scratch, { recursive: true, force: true });
}
