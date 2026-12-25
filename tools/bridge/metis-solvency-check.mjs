// Exercise the same authenticated cuts for every controlled asset scenario.
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { gzipSync, gunzipSync } from "node:zlib";
import { tmpdir } from "node:os";
import { execFileSync } from "node:child_process";
import { encodeAbiParameters, keccak256, parseAbiParameters, zeroAddress } from "viem";
const [dir, rpc] = process.argv.slice(2);
const work = resolve(dir);
const archive = process.env.METIS_SOLVENCY_ARCHIVE;
const load = (p) => JSON.parse(readFileSync(join(work, p)));
const cfg = load("bridge.json");
const kind = process.env.METIS_BRIDGE_ASSET;
assert(["asset", "eth", "metis"].includes(kind));
const metis = kind === "metis";
const token = (metis ? cfg.l1MetisToken : kind === "eth" ? zeroAddress : cfg.l1Token).toLowerCase();
const waiting = metis ? "disabled" : "in-flight";
let initial;
for (const [range, backing, issued, em, me] of [
  ["asset-enabled", 0n, 0n, 0n, 0n],
  ["asset-minted", 1234838n, 1234567n, 271n, 0n],
  ["asset-return", 1234838n, 1229873n, 271n, 4694n],
  ["asset-refunded", 1230000n, 1230000n, 0n, 0n],
]) {
  const result = JSON.parse(
    execFileSync("node", ["tools/bridge/metis-solvency.mjs", work, rpc, range, archive]),
  );
  assert.equal(result.status, "solvent");
  const row = result.assets.find((a) => a.token === token);
  initial ??= BigInt(row.R);
  assert.deepEqual(
    [BigInt(row.B), BigInt(row.R), BigInt(row.P_EM), BigInt(row.P_ME), BigInt(row.margin)],
    [initial + backing, initial + issued, em, me, 0n],
  );
  assert.equal(row.representations.length, 1);
  if (kind === "asset") assert.equal(BigInt(row.bookDifference), 0n);
  assert.equal(BigInt(result.pendingEMWei), metis ? em : 0n);
  assert.equal(BigInt(result.pendingMEWei), metis ? me : 0n);
  assert.equal(BigInt(result.marginWei), 0n);
  if (range === "asset-minted")
    assert(
      result.messages.some((m) => m.status === waiting && m.direction === 0 && m.amount === "271"),
    );
  if (range === "asset-return")
    assert(result.messages.some((m) => m.status === "unpaid-refund" && m.amount === "271"));
  if (range === "asset-refunded")
    for (const amount of ["271", "127"])
      assert(result.messages.some((m) => m.status === "paid" && m.amount === amount));
}

const range = "asset-return";
const material = range + ".solvency-openings.json",
  history = range + ".solvency-ethereum.json.gz";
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
    range + ".solvency-metis.json.gz",
  ])
    symlinkSync(join(work, name), join(scratch, name));
  const check = (checkpoint = report.checkpoint, env = process.env) =>
    execFileSync(
      "node",
      ["tools/bridge/metis-solvency.mjs", scratch, "--offline", range, archive, checkpoint],
      { stdio: ["ignore", "pipe", "pipe"], env },
    );
  writeFileSync(join(scratch, material), JSON.stringify(original));
  const originalHistory = readFileSync(join(work, history));
  const rows = gunzipSync(originalHistory).toString().trim().split("\n");
  assert.throws(
    () => check(load("asset-enabled.solvency.json").checkpoint),
    /independently registered checkpoint required/,
  );
  writeFileSync(join(scratch, history), gzipSync(rows.slice(0, -1).join("\n")));
  assert.throws(check, /incomplete bridge history/);
  const block = rows.findIndex((line) => JSON.parse(line).Receipts?.length);
  assert.notEqual(block, -1);
  const altered = JSON.parse(rows[block]);
  altered.Receipts.pop();
  rows[block] = JSON.stringify(altered);
  writeFileSync(join(scratch, history), gzipSync(rows.join("\n")));
  assert.throws(check, /receipt trie root mismatch/);
  writeFileSync(join(scratch, history), originalHistory);
  assert.deepEqual(JSON.parse(check()), report);
  // Keep the authenticated facts identical, and remove one unit of legally
  // attributable funds. The resulting shortfall must be distinguishable
  // from a missing or mismatched proof.
  const layouts = { L1Hash: report.l1Hash, Tokens: {} };
  for (const row of report.assets) {
    const entry = { Excluded: row.token === token ? 1 : 0 };
    if (row.token !== zeroAddress) {
      const opening = original.L1[row.token];
      assert.equal(opening.storageProof.length, 1);
      entry.CodeHash = opening.codeHash;
      entry.EscrowBalanceSlot = opening.storageProof[0].key;
    }
    layouts.Tokens[row.token] = entry;
  }
  const layoutFile = join(scratch, "accounting-layouts.json");
  const recheck = () =>
    check(report.checkpoint, { ...process.env, METIS_ASSET_LAYOUTS: layoutFile });
  writeFileSync(layoutFile, JSON.stringify(layouts));
  assert.throws(recheck, (error) => {
    const result = JSON.parse(error.stdout);
    assert.equal(result.status, "deficit");
    assert.equal(result.assets.find((row) => row.token === token).margin, "-1");
    return true;
  });
  layouts.L1Hash = load("asset-enabled.solvency.json").l1Hash;
  writeFileSync(layoutFile, JSON.stringify(layouts));
  assert.throws(recheck, /another Ethereum cut/);
  const inbound = report.messages.find((m) => m.direction === 0 && m.status === "unpaid-refund");
  const outbound = report.messages.find((m) => m.direction === 1 && m.status === waiting);
  for (const [address, id, slot] of [
    [cfg.l1Hub, inbound.messageID, 3n],
    [cfg.l1Dispatcher, outbound.messageID, 0n],
  ]) {
    const key = keccak256(encodeAbiParameters(parseAbiParameters("bytes32,uint256"), [id, slot]));
    const entry = original.L1[address.toLowerCase()];
    const proofs = entry.storageProof;
    entry.storageProof = proofs.filter((proof) => proof.key !== key);
    assert.equal(entry.storageProof.length, proofs.length - 1);
    writeFileSync(join(scratch, material), JSON.stringify(original));
    assert.throws(check, /missing Ethereum storage proof/);
    entry.storageProof = proofs;
  }
} finally {
  rmSync(scratch, { recursive: true, force: true });
}
