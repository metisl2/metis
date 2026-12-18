import { saveTask, waitForRegistration } from "../genesis/registration-task.mjs";
import { checkpointRecoveryCommand } from "../go-command.mjs";
import { historicalBoundary } from "../l1/preset.mjs";
// Archive and re-verify both historical records under the same registered checkpoint.
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import { requestAcceptedFinalityEvidence } from "./accepted.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, renameSync, writeFileSync, mkdirSync } from "node:fs";
import { join } from "node:path";
import { createPublicClient, defineChain, http } from "viem";
import { nativeAccepted } from "./native.mjs";
const [work, mode = "cross-fork", selected] = process.argv.slice(2);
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
  load("window/settlement-" + (mode === "reorg" || mode === "fulu" ? "fulu" : "gloas") + ".json");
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
await waitForRegistration(client, { address: route.registry, abi: abi("HistoryRegistry") }, id);
async function beacon(endpoint, ssz = false) {
  const res = await fetch(new URL(endpoint, bn1), {
    headers: { accept: ssz ? "application/octet-stream" : "application/json" },
  });
  if (!res.ok) throw Error(endpoint + ": " + res.status);
  return ssz ? Buffer.from(await res.arrayBuffer()) : (await res.json()).data;
}
const state = dir + "/" + id + ".checkpoint.ssz";
// Reuse the registered state for later openings after the Beacon node prunes it.
if (!existsSync(path(state))) {
  const raw = await beacon("/eth/v2/debug/beacon/states/" + registration.StateRoot, true);
  const temporary = path(state) + "." + process.pid + ".tmp";
  writeFileSync(temporary, raw);
  renameSync(temporary, path(state));
}
const cli = (cmd, ...args) =>
  execFileSync(
    ...checkpointRecoveryCommand([
      cmd,
      "--checkpoint-id",
      id,
      "--registration",
      path(dir + "/" + id + ".registration.json"),
      "--preset",
      auth.preset ?? "mainnet",
      "--gloas-epoch",
      auth.gloasEpoch,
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
    block = signed.data;
    break;
  }
  assert.equal(res.status, 404);
  slot--;
}
const body = block.message.body;
const blockHash =
  body.execution_payload?.block_hash ?? body.signed_execution_payload_bid.message.parent_block_hash;
const el = await client.request({ method: "eth_getBlockByHash", params: [blockHash, false] });
// Long gaps in beacon block production can leave even a later registered
// checkpoint pointing at an execution block preceding this acceptance.
if (demand && BigInt(el.number) < BigInt(demand.blockNumber)) process.exit(75);
save(dir + "/execution.json", el);
writeFileSync(path(dir + "/target.ssz"), await beacon("/eth/v2/beacon/blocks/" + slot, true));
const periodArgs = [];
const end = historicalBoundary(auth.preset, registration.Slot, slot);
if (end !== null) {
  const periodFile = path(dir + "/period.state.ssz");
  writeFileSync(periodFile, await beacon("/eth/v2/debug/beacon/states/" + end, true));
  periodArgs.push("--period", periodFile);
}
const history = parseProtocolJSON(
  cli(
    "build",
    "--state",
    path(state),
    "--slot",
    String(slot),
    "--block",
    path(dir + "/target.ssz"),
    "--execution",
    path(dir + "/execution.json"),
    ...periodArgs,
  ),
);
for (const name of selected ? [selected] : mode === "reorg" ? ["fulu"] : ["fulu", "gloas"]) {
  const { acceptedID, height } = demand ?? load(name + ".accepted.json");
  const { verified } = await requestAcceptedFinalityEvidence(
    path("route.json"),
    path(dir),
    acceptedID,
    id,
    registration,
    auth.gloasEpoch,
    history,
    blockHash,
  );
  const native = nativeAccepted(work, acceptedID, id, true);
  assert.equal(BigInt(native.H), BigInt(height));
  assert.equal(native.BlockID, verified.BlockID);
  if (!demand) {
    const { Post: post, PostOutbox } = load(name + ".inputs.json");
    assert.deepEqual(verified.Outbox, PostOutbox);
    for (const k of ["H", "E", "BlockID", "ConsensusRoot", "ExecutionHash", "ExecutionRoot"])
      assert.equal(verified[k], post[k]);
  }
}
