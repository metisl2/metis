// Preserve what each signer actually observed for the authenticated Genesis anchor.
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import assert from "node:assert/strict";

const [network, sources] = process.argv.slice(2);
const { bn0, el0, bn1, el1 } = JSON.parse(readFileSync(sources));
const anchor = JSON.parse(
  execFileSync("go", ["run", "./cmd/metis-node", "genesis", "authenticate", "--network", network]),
);
assert.notEqual(new URL(bn0).href, new URL(bn1).href);
assert.notEqual(new URL(el0).href, new URL(el1).href);
async function observe(cl, el) {
  const beacon = await fetch(cl + "/eth/v1/beacon/headers/" + anchor.BeaconSlot);
  assert.ok(beacon.ok);
  const header = await beacon.json();
  const execution = await fetch(el, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: 1,
      method: "eth_getBlockByNumber",
      params: ["0x" + anchor.Number.toString(16), false],
    }),
  });
  assert.ok(execution.ok);
  const { result } = await execution.json();
  assert.equal(header.finalized, true);
  assert.equal(header.execution_optimistic, false);
  assert.equal(header.data.canonical, true);
  assert.equal(header.data.root, anchor.Finality);
  assert.equal(result.hash, anchor.Execution);
  assert.equal(Number(result.number), anchor.Number);
  return {
    Finalized: header.finalized,
    ExecutionOptimistic: header.execution_optimistic,
    Canonical: header.data.canonical,
    BeaconRoot: header.data.root,
    ExecutionHash: result.hash,
    ExecutionNumber: Number(result.number),
  };
}

const Validator = await observe(bn0, el0);
const Sequencer = await observe(bn1, el1);
console.log(JSON.stringify({ Validator, Sequencer }, null, 2));
