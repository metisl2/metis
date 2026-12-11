import { checkpointRecoveryCommand } from "../go-command.mjs";
import { historicalBoundary } from "../l1/preset.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync, mkdirSync } from "node:fs";
import { join } from "node:path";
import { waitForRegistration } from "../genesis/registration-task.mjs";
import {
  createPublicClient,
  encodeAbiParameters,
  parseAbiParameters,
  keccak256,
  stringToHex,
  http,
} from "viem";

// The registration worker also opens every fact before paying to register a new checkpoint.
export async function verifyRangeHistory(
  work,
  name,
  facts,
  checkpoint,
  { requireRegistered = true } = {},
) {
  assert.ok(facts.length > 0);
  const read = (name) => parseProtocolJSON(readFileSync(join(work, name)));
  const route = read("route.json");
  const auth = read("source/authority.json");
  const reader = createPublicClient({ transport: http(route.execution) });
  const abi = JSON.parse(
    readFileSync("contracts/out/HistoryRegistry.sol/HistoryRegistry.json"),
  ).abi;
  const r = checkpoint.registration;
  const computed = keccak256(
    encodeAbiParameters(
      parseAbiParameters("bytes32,bytes32,bytes32,uint64,uint64,bytes32,bytes32,bytes32"),
      [
        keccak256(stringToHex("METIS_HISTORY_CHECKPOINT_V1")),
        r.Network,
        r.Instance,
        BigInt(r.Epoch),
        BigInt(r.Slot),
        r.BlockRoot,
        r.StateRoot,
        r.Profile,
      ],
    ),
  );
  assert.equal(computed, checkpoint.id);
  if (requireRegistered)
    await waitForRegistration(reader, { address: route.registry, abi }, checkpoint.id);
  const dir = join(work, "range-history", name);
  mkdirSync(dir, { recursive: true });
  const regPath = join(dir, "registration.json");
  writeFileSync(regPath, stringifyProtocolJSON(checkpoint.registration));
  const run = (op, ...args) =>
    execFileSync(
      ...checkpointRecoveryCommand([
        op,
        "--checkpoint-id",
        checkpoint.id,
        "--registration",
        regPath,
        "--preset",
        auth.preset ?? "mainnet",
        "--gloas-epoch",
        auth.gloasEpoch,
        ...args,
      ]),
      { encoding: "utf8" },
    );
  const bytes = async (path, file) => {
    const res = await fetch(new URL(path, route.beacon), {
      headers: { accept: "application/octet-stream" },
    });
    if (!res.ok) throw Error(path + ": " + res.status);
    writeFileSync(file, Buffer.from(await res.arrayBuffer()));
  };
  const state = join(dir, "state.ssz");
  const periods = new Set();
  let fetched = false;
  for (const fact of facts) {
    assert.ok(fact.Slot <= r.Slot, "range history newer than checkpoint");
    const block = join(dir, fact.BeaconRoot + ".ssz");
    await bytes("/eth/v2/beacon/blocks/" + fact.BeaconRoot, block);
    if (fact.Slot === r.Slot) {
      assert.equal(fact.BeaconRoot, r.BlockRoot);
      run("verify-block", block, fact.ExecutionHash);
      continue;
    }
    if (!fetched) {
      await bytes("/eth/v2/debug/beacon/states/" + r.Slot, state);
      fetched = true;
    }
    const execution = join(dir, fact.ExecutionHash + ".json");
    writeFileSync(
      execution,
      JSON.stringify(
        await reader.request({ method: "eth_getBlockByHash", params: [fact.ExecutionHash, false] }),
      ),
    );
    const periodArgs = [];
    const end = historicalBoundary(auth.preset, r.Slot, fact.Slot);
    if (end !== null) {
      const file = join(dir, end + ".state.ssz");
      if (!periods.has(end)) {
        await bytes("/eth/v2/debug/beacon/states/" + end, file);
        periods.add(end);
      }
      periodArgs.push("--period", file);
    }
    const opening = run(
      "build",
      "--expected-block-root",
      fact.BeaconRoot,
      "--slot",
      String(fact.Slot),
      "--state",
      state,
      "--block",
      block,
      "--execution",
      execution,
      ...periodArgs,
    );
    writeFileSync(join(dir, fact.BeaconRoot + ".opening.json"), opening);
  }
}
