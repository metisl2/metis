import { saveTask, waitForRegistration } from "../genesis/registration-task.mjs";
import { setTimeout as delay } from "node:timers/promises";
import { checkpointRecoveryCommand, goCommand } from "../go-command.mjs";
import { beaconPreset, historicalBoundary } from "../l1/preset.mjs";
// Archive and re-verify both historical records under the same registered checkpoint.
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import {
  requestAcceptedFinalityEvidence,
  getAcceptedFinalityEvidence,
  finalityValues,
} from "./accepted.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, renameSync, writeFileSync, mkdirSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  decodeFunctionData,
  http,
} from "viem";
import { mnemonicToAccount } from "viem/accounts";
const [work, mode = "cross-fork", selected, submission] = process.argv.slice(2);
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
const wallet = createWalletClient({ chain, transport: http(el0) });
const signer = mnemonicToAccount("test test test test test test test test test test test junk");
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
const artifact = (name, address) => ({ address, abi: abi(name) });
const finality = artifact("L1AcceptedFinalityVerifier", route.finality);
const receipts = createPublicClient({ chain, transport: http(el0) });
for (const name of selected ? [selected] : mode === "reorg" ? ["fulu"] : ["fulu", "gloas"]) {
  const { acceptedID, height } = demand ?? load(name + ".accepted.json");
  const {
    verified,
    publicValues: values,
    proof,
  } = await requestAcceptedFinalityEvidence(
    path("route.json"),
    path(dir),
    acceptedID,
    id,
    registration,
    auth.gloasEpoch,
    history,
    blockHash,
  );
  assert.equal(
    BigInt(getAcceptedFinalityEvidence(path(dir), acceptedID, id).verified.H),
    BigInt(height),
  );
  if (!demand) {
    const { Post: post, PostOutbox } = load(name + ".inputs.json");
    assert.deepEqual(verified.Outbox, PostOutbox);
    for (const k of ["H", "E", "BlockID", "ConsensusRoot", "ExecutionHash", "ExecutionRoot"])
      assert.equal(verified[k], post[k]);
  }
  const fixture = artifact("DevelopmentProofFixtures", route.finalityVerifier);
  if (
    !(await receipts.readContract({ ...fixture, functionName: "verify", args: [values, proof] }))
  ) {
    const hash = await wallet.writeContract({
      ...fixture,
      account: signer,
      functionName: "pin",
      args: [values, proof],
    });
    const receipt = await receipts.waitForTransactionReceipt({ hash, pollingInterval: 500 });
    assert.equal(receipt.status, "success");
  }
  // Static publication verifies this exact pair at the Beacon-finalized execution
  // hash. A mined development fixture pin can still be ahead of that view.
  if (submission === "--finalized-fixture" || submission === "--wallet-finality") {
    const slotMs = Number(auth.slotSeconds) * 1000;
    const deadline = Date.now() + 4 * beaconPreset(auth.preset).slotsPerEpoch * slotMs;
    for (;;) {
      const cut = JSON.parse(
        execFileSync(
          ...goCommand(process.env.METIS_EXECUTOR_BIN, "./cmd/metis-executor", [
            "proof",
            "verify-registration",
            "--work",
            work,
            "--checkpoint-id",
            id,
          ]),
        ),
      );
      if (
        await client.readContract({
          ...fixture,
          functionName: "verify",
          args: [values, proof],
          blockHash: cut.Execution,
          requireCanonical: true,
        })
      )
        break;
      assert(Date.now() < deadline, "fixture pin did not become usable at finalized execution");
      await delay(slotMs);
    }
  }
  if (submission === "--wallet-finality") continue;
  if (
    !(await receipts.readContract({
      ...finality,
      functionName: "isAcceptedFinalized",
      args: [acceptedID],
    }))
  ) {
    const actor = mnemonicToAccount("test test test test test test test test test test test junk", {
      addressIndex: 1,
    });
    const hash = await wallet.writeContract({
      ...finality,
      account: actor,
      functionName: "authenticateAcceptedFinality",
      args: [acceptedID, id, proof],
    });
    const receipt = await receipts.waitForTransactionReceipt({ hash, pollingInterval: 500 });
    assert.equal(receipt.status, "success");
  }
  const first = dir + "/" + acceptedID + ".authentication.json";
  const events = await receipts.getContractEvents({
    ...finality,
    eventName: "AcceptedFinalized",
    args: { acceptedID },
    fromBlock: BigInt(route.fromBlock),
    toBlock: "latest",
    strict: true,
  });
  assert.equal(events.length, 1);
  const event = events[0];
  const tx = await receipts.getTransaction({ hash: event.transactionHash });
  const call = decodeFunctionData({ abi: finality.abi, data: tx.input });
  assert.equal(call.functionName, "authenticateAcceptedFinality");
  const [firstID, firstCheckpoint, firstProof] = call.args;
  assert.equal(firstID, acceptedID);
  assert.equal(firstCheckpoint, event.args.checkpoint);
  save(first, {
    acceptedID,
    checkpoint: firstCheckpoint,
    publicValues: finalityValues(route, firstCheckpoint, acceptedID),
    proof: firstProof,
    transactionHash: event.transactionHash,
    blockHash: event.blockHash,
  });
  assert.equal(
    await receipts.readContract({
      ...finality,
      functionName: "isAcceptedFinalized",
      args: [acceptedID],
    }),
    true,
  );
}
