import { saveTask, waitForRegistration } from "../genesis/registration-task.mjs";
import { checkHistoryCheckpoint, checkpointRuleFlags } from "../genesis/checkpoint.mjs";
import { checkpointRecoveryCommand } from "../go-command.mjs";
import { historicalBoundary } from "../l1/preset.mjs";
// Archive and re-verify both historical records under the same registered checkpoint.
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import { requestAcceptedFinalityEvidence } from "./accepted.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, renameSync, rmSync, writeFileSync, mkdirSync } from "node:fs";
import { join } from "node:path";
import { createPublicClient, defineChain, http } from "viem";
import { nativeAccepted } from "./native.mjs";
const [work, mode = "ranges", selected] = process.argv.slice(2);
const path = (n) => join(work, n);
const load = (n) => parseProtocolJSON(readFileSync(path(n)));
const save = (n, v) => saveTask(path(n), v, stringifyProtocolJSON);
const route = load("route.json"),
  { el0, bn1, el1 } = parseProtocolJSON(
    readFileSync(process.env.METIS_L1_SOURCES ?? path("sources.json")),
  );
const auth = load("source/authority.json");
const demand = mode === "accepted-demand" ? load("window/accepted-" + selected + ".json") : null;
if (demand) {
  assert.equal(demand.acceptedID, selected);
  assert.equal(demand.settlement, route.address);
  assert.equal(demand.instance, route.instance);
  assert.equal(demand.network, route.genesisHash);
  assert.equal(demand.metisNetwork, route.network);
}
const { id, registration } =
  demand?.checkpoint ??
  load("window/settlement-" + (mode === "reorg" || mode === "first" ? "first" : "next") + ".json");
const rules = checkHistoryCheckpoint({ id, registration }, route, auth);
const dir = "accepted-finality";
mkdirSync(path(dir), { recursive: true });
save(dir + "/" + id + ".registration.json", registration);
const chain = defineChain({
  id: 754157,
  name: "Development",
  nativeCurrency: { name: "ETH", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [el0] } },
});
const client = createPublicClient({ chain, transport: http(el1) });
const abi = (name) =>
  JSON.parse(readFileSync("contracts/out/" + name + ".sol/" + name + ".json")).abi;
await waitForRegistration(
  client,
  { address: route.registry, abi: abi("HistoryRegistry") },
  id,
  registration.HistoryVersion,
);
async function beacon(endpoint, ssz = false) {
  const res = await fetch(new URL(endpoint, bn1), {
    headers: { accept: ssz ? "application/octet-stream" : "application/json" },
  });
  if (!res.ok) throw Error(endpoint + ": " + res.status);
  return ssz ? Buffer.from(await res.arrayBuffer()) : (await res.json()).data;
}
const cli = (cmd, ...args) =>
  execFileSync(
    ...checkpointRecoveryCommand([
      cmd,
      "--checkpoint-id",
      id,
      "--registration",
      path(dir + "/" + id + ".registration.json"),
      ...checkpointRuleFlags(rules),
      ...args,
    ]),
    { encoding: "utf8" },
  );
// The Gloas bid authenticates the selected parent's execution hash.
let slot = BigInt(registration.Slot) - 1n,
  block;
while (slot > 0) {
  const res = await fetch(new URL("/eth/v2/beacon/blocks/" + slot, bn1));
  if (res.ok) {
    const signed = await res.json();
    assert.equal(signed.execution_optimistic, false);
    assert.equal(signed.version, "gloas");
    block = signed.data;
    break;
  }
  assert.equal(res.status, 404);
  slot--;
}
const body = block.message.body;
const blockHash = body.signed_execution_payload_bid.message.parent_block_hash;
const el = await client.request({ method: "eth_getBlockByHash", params: [blockHash, false] });
// Long gaps in beacon block production can leave even a later registered
// checkpoint pointing at an execution block preceding this acceptance.
if (demand && BigInt(el.number) < BigInt(demand.blockNumber)) process.exit(75);
save(dir + "/execution.json", el);
writeFileSync(path(dir + "/target.ssz"), await beacon("/eth/v2/beacon/blocks/" + slot, true));
const periodArgs = [];
const end = historicalBoundary(rules.preset, registration.Slot, slot);
if (end !== null) {
  const periodFile = path(dir + "/period.state.ssz");
  writeFileSync(periodFile, await beacon("/eth/v2/debug/beacon/states/" + end, true));
  periodArgs.push("--period", periodFile);
}
// Older finalized states can still be served by slot after the Beacon
// node drops its root index. The slot only locates bytes. Anchor.Build
// checks their SSZ root against this exact registration before caching.
const state = path(dir + "/" + id + ".checkpoint.ssz");
const buildHistory = (file) =>
  parseProtocolJSON(
    cli(
      "build",
      "--state",
      file,
      "--slot",
      String(slot),
      "--block",
      path(dir + "/target.ssz"),
      "--execution",
      path(dir + "/execution.json"),
      ...periodArgs,
    ),
  );
async function openHistory() {
  if (existsSync(state)) return buildHistory(state);
  const raw = await beacon("/eth/v2/debug/beacon/states/" + registration.Slot, true);
  const temporary = state + "." + process.pid + ".tmp";
  try {
    writeFileSync(temporary, raw);
    const opening = buildHistory(temporary);
    renameSync(temporary, state);
    return opening;
  } finally {
    rmSync(temporary, { force: true });
  }
}
const history = await openHistory();
for (const name of selected ? [selected] : mode === "reorg" ? ["first"] : ["first", "next"]) {
  const { acceptedID, height } = demand ?? load(name + ".accepted.json");
  const { verified } = await requestAcceptedFinalityEvidence(
    path("route.json"),
    path(dir),
    acceptedID,
    id,
    registration,
    auth,
    history,
    blockHash,
  );
  // A mined registration can take more than two minutes to finalize on
  // a mainnet preset even with the local two-second slots.
  const waitSeconds = Math.max(120, 4 * rules.slotsPerEpoch * auth.slotSeconds);
  const native = nativeAccepted(work, acceptedID, id, `${waitSeconds}s`);
  assert.equal(BigInt(native.H), BigInt(height));
  assert.equal(native.BlockID, verified.BlockID);
  if (!demand) {
    const { Post: post, PostOutbox, BatchCommitment } = load(name + ".inputs.json");
    assert.equal(verified.BatchCommitment, BatchCommitment);
    assert.equal(verified.ProofConfigHash, load(name + ".accepted.json").proofConfigHash);
    assert.deepEqual(verified.Outbox, PostOutbox);
    for (const k of ["H", "E", "BlockID", "ConsensusRoot", "ExecutionHash", "ExecutionRoot"])
      assert.equal(verified[k], post[k]);
  }
}
