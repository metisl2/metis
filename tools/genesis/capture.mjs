import { beaconPreset } from "../l1/preset.mjs";
import { checkReference } from "./reference.mjs";
// Fetch the light-client proof from a serving node and confirm the same finalized,
// fully executed history on independently operated reference CL and EL clients.
import { readFile, writeFile, mkdtemp, rm, link, copyFile } from "node:fs/promises";
import { dirname, join } from "node:path";
import { execFileSync } from "node:child_process";

const [authority, beacon, execution, referenceBeacon, referenceExecution, output, referenceOutput] =
  process.argv.slice(2);
if (!output)
  throw Error(
    "usage: node tools/genesis/capture.mjs AUTHORITY BEACON EL REFERENCE_BEACON REFERENCE_EL OUTPUT [REFERENCE_OUTPUT]",
  );
for (const [source, reference] of [
  [beacon, referenceBeacon],
  [execution, referenceExecution],
]) {
  if (new URL(source).href === new URL(reference).href)
    throw Error("source and reference endpoints must be distinct");
}
const auth = JSON.parse(await readFile(authority));
async function json(url, options) {
  const response = await fetch(url, { signal: AbortSignal.timeout(30000), ...options });
  if (!response.ok) throw Error(`HTTP ${response.status} on ${new URL(url).pathname}`);
  return response.json();
}
async function rpc(url, method, params) {
  const body = JSON.stringify({ jsonrpc: "2.0", id: 1, method, params });
  const answer = await json(url, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body,
  });
  if (!answer.result) throw Error(`missing RPC result for ${method}`);
  return answer.result;
}
let executionGenesis;
for (const url of [execution, referenceExecution]) {
  const genesis = await rpc(url, "eth_getBlockByNumber", ["0x0", false]);
  executionGenesis = genesis;
  if (
    genesis.hash !== auth.genesis ||
    BigInt(await rpc(url, "eth_chainId", [])) !== BigInt(auth.chain.chainId)
  )
    throw Error("EL network mismatch");
}
const hoodi = JSON.parse(
  await readFile(new URL("../../spec/protocol/hoodi.json", import.meta.url)),
);
const publicNetwork = auth.genesis === hoodi.genesis;
const preset = beaconPreset(auth.preset);
if (auth.preset !== (publicNetwork ? hoodi.preset : "minimal"))
  throw Error("unsupported capture network or preset");
for (const url of [beacon, referenceBeacon]) {
  const { data: spec } = await json(url + "/eth/v1/config/spec");
  if (
    spec.GLOAS_FORK_EPOCH !== String(publicNetwork ? hoodi.gloasEpoch : 0) ||
    Number(spec.SECONDS_PER_SLOT) !== auth.slotSeconds ||
    spec.GLOAS_FORK_VERSION !== auth.lightClient.ForkVersion ||
    spec.PRESET_BASE !== auth.preset ||
    Number(spec.SYNC_COMMITTEE_SIZE) !== preset.committeeSize ||
    Number(spec.SLOTS_PER_EPOCH) !== preset.slotsPerEpoch ||
    Number(spec.EPOCHS_PER_SYNC_COMMITTEE_PERIOD) !== preset.epochsPerPeriod ||
    Number(spec.SLOTS_PER_HISTORICAL_ROOT) !== preset.historicalSlots
  )
    throw Error("Beacon preset mismatch");
  const { data } = await json(url + "/eth/v1/beacon/genesis");
  if (
    data.genesis_validators_root !== auth.beaconGenesis.genesis_validators_root ||
    data.genesis_time !== auth.beaconGenesis.genesis_time
  )
    throw Error("Beacon network mismatch");
}
const base = beacon + "/eth/v1/beacon/light_client/";
const bootstrap = await json(base + "bootstrap/" + auth.lightClient.Checkpoint);
const light = await json(base + "finality_update");
const finalized = light.data.finalized_header;
if (light.version !== "gloas") throw Error("Gloas finality required");
const target = finalized.execution_block_hash;
const header = await rpc(execution, "eth_getBlockByHash", [target, false]);
const reference = await rpc(referenceExecution, "eth_getBlockByNumber", [header.number, false]);
const checkpoint = await json(referenceBeacon + "/eth/v1/beacon/headers/" + finalized.beacon.slot);
if (header.hash !== target) throw Error("primary execution hash differs from finalized payload");
for (const [field, v] of Object.entries(finalized.beacon)) {
  if (checkpoint.data.header.message[field] !== v)
    throw Error("reference finalized Beacon header mismatch");
}
const period = (slot) => Math.floor(Number(slot) / (preset.slotsPerEpoch * preset.epochsPerPeriod));
const updates = [];
for (
  let p = period(bootstrap.data.header.beacon.slot);
  p < period(light.data.signature_slot);
  p++
) {
  const rows = await json(base + `updates?start_period=${p}&count=1`);
  if (rows.length !== 1) throw Error("missing committee transition");
  updates.push(rows[0]);
}
// Retain only header fields from the execution RPC block responses.
for (const block of [header, executionGenesis]) {
  for (const key of ["transactions", "size", "uncles", "withdrawals", "totalDifficulty"])
    delete block[key];
}
const stage = await mkdtemp(join(dirname(output), ".capture-"));
try {
  const file = join(stage, "evidence.json");
  await writeFile(
    file,
    JSON.stringify({ light, header, executionGenesis, bootstrap, updates }, null, 2) + "\n",
  );
  await copyFile(authority, join(stage, "authority.json"));
  const result = execFileSync(
    "go",
    ["run", "./cmd/metis-node", "genesis", "authenticate", "--network", stage],
    { stdio: ["ignore", "pipe", "inherit"] },
  );
  checkReference(JSON.parse(result), checkpoint, reference);
  process.stdout.write(result);
  if (referenceOutput) {
    const observed = {
      beaconRoot: checkpoint.data.root,
      beaconSlot: Number(checkpoint.data.header.message.slot),
      executionHash: reference.hash,
      executionNumber: Number(reference.number),
    };
    await writeFile(referenceOutput, JSON.stringify(observed, null, 2) + "\n");
  }
  await link(file, output);
} finally {
  await rm(stage, { recursive: true, force: true });
}
