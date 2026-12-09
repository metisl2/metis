// Check the complete admitted prefix against independently produced joint commits.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { createPublicClient, http, fromRlp, bytesToHex } from "viem";
import { checkRecoverySource } from "./check-recovery-source.mjs";
const [work, partialTx, lastTx] = process.argv.slice(2);
const json = (p) => JSON.parse(readFileSync(join(work, p)));
const route = json("route.json"),
  node = createPublicClient({ transport: http(route.execution) });
const expected = [];
for (let h = 1; h < 5; h++) {
  const [parent] = fromRlp(bytesToHex(readFileSync(join(work, "history", h + 1 + ".witness.rlp"))));
  const [H, E, Time, ...roots] = parent;
  expected.push({
    H: Number(BigInt(H === "0x" ? 0 : H)),
    E: Number(BigInt(E === "0x" ? 0 : E)),
    Time: Number(BigInt(Time)),
    BlockID: roots[0],
    ConsensusRoot: roots[1],
    ExecutionHash: roots[2],
    ExecutionRoot: roots[3],
  });
}
expected.push(json("head.json"));
// The independent reader may still be catching up to the publisher's receipt.
const [receipt, early] = await Promise.all(
  [lastTx, partialTx].map((hash) =>
    node.waitForTransactionReceipt({
      hash,
      checkReplacement: false,
      timeout: 240_000,
      pollingInterval: 1_000,
    }),
  ),
);
assert.equal(receipt.status, "success");
assert.equal(early.status, "success");
function derive(at) {
  const args = [
    "tools/da/derive.mjs",
    join(work, "route.json"),
    join(work, "source"),
    join(work, "independent"),
    join(work, "history"),
    "--records",
    join(work, "history"),
    "--prepared-index",
    join(work, "first.json"),
    "--prepared-index",
    join(work, "tail.jsonl"),
  ];
  if (at) args.push("--at", at);
  return JSON.parse(execFileSync(process.execPath, args, { encoding: "utf8" }));
}
const deadline = Date.now() + 360000;
let view;
do {
  const safe = await node.getBlock({ blockTag: "safe" });
  if (safe.number >= receipt.blockNumber) {
    view = derive();
    if (view.verifiedReplay?.H === 5) break;
  }
  await delay(2000);
} while (Date.now() < deadline);
assert.deepEqual(view?.heights, expected);
assert.deepEqual(view.verifiedReplay, expected.at(-1));
assert.deepEqual(view.unavailable, []);
const wrongRoute = join(work, "wrong-profile.json");
writeFileSync(wrongRoute, JSON.stringify({ ...route, settlementProfile: "0x" + "00".repeat(32) }));
assert.throws(
  () =>
    execFileSync(
      process.execPath,
      ["tools/da/derive.mjs", wrongRoute, join(work, "source"), "--anchor"],
      { stdio: "pipe" },
    ),
  (err) => err.stderr.toString().includes("unexpected settlement profile"),
);
const genesisView = derive((await node.getBlock({ blockNumber: BigInt(route.fromBlock) })).hash);
assert.deepEqual(genesisView.heights, []);
assert.equal(genesisView.verifiedReplay, null);
const reduced = derive(early.blockHash);
assert.deepEqual(reduced.heights, expected.slice(0, 2));
assert.deepEqual(reduced.verifiedReplay, expected[1]);
const partial = JSON.parse(readFileSync(join(work, "tail.jsonl"), "utf8").trim().split("\n")[0]);
assert.deepEqual(reduced.next, {
  height: 3,
  reason: "publicationIncomplete",
  batchID: partial.ID,
  startHeight: partial.Manifest.startHeight,
  endHeight: partial.Manifest.endHeight,
  blobIndex: 0,
});
await checkRecoverySource(
  work,
  route,
  early.blockHash,
  json("first.json").ID,
  expected.slice(0, 2),
);
const restored = derive(receipt.blockHash);
assert.deepEqual(restored.heights, expected);
const acceptance = JSON.stringify(
  {
    heights: expected.map((h) => [h.H, h.E]),
    partial: reduced.verifiedReplay.H,
    restored: restored.verifiedReplay,
  },
  null,
  2,
);
writeFileSync(join(work, "acceptance.json"), acceptance + "\n");
console.log(acceptance);
