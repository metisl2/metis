// Permissionless evidence reader for an approved development Settlement deployment.
import { checkHistoryCheckpoint, checkpointRuleFlags } from "../genesis/checkpoint.mjs";
import { waitForRegistration } from "../genesis/registration-task.mjs";
import { batchCommitment } from "@metisl2/sdk/settlement";
import { acceptedSlots } from "./accepted-layout.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import { checkpointRecoveryCommand } from "../go-command.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import {
  createPublicClient,
  encodeAbiParameters,
  encodeFunctionData,
  decodeFunctionResult,
  http,
  isHash,
  keccak256,
  parseAbiParameters,
  stringToHex,
} from "viem";
const abi = (name) =>
  JSON.parse(readFileSync("contracts/out/" + name + ".sol/" + name + ".json")).abi;
const json = (p) => parseProtocolJSON(readFileSync(p));
const write = (path, data) => {
  const tmp = path + "." + process.pid;
  writeFileSync(tmp, stringifyProtocolJSON(data));
  renameSync(tmp, path);
};
const file = (dir, id, cp) => {
  if (!isHash(id) || !isHash(cp)) throw Error("invalid evidence identity");
  return join(dir, id + "." + cp + ".evidence.json");
};

export async function readAcceptedRecord(route, id, blockHash) {
  assert.ok(isHash(id) && isHash(blockHash));
  const client = createPublicClient({ transport: http(route.execution) });
  const block = await client.getBlock({ blockHash });
  const contract = { address: route.address, abi: abi("L1Settlement") };
  const logs = await client.getContractEvents({
    ...contract,
    eventName: "RangeAccepted",
    args: { acceptedID: id },
    fromBlock: BigInt(route.fromBlock),
    toBlock: block.number,
    strict: true,
  });
  if (logs.length !== 1) throw Error("AcceptedID unavailable in selected L1 view");
  const data = await client.request({
    method: "eth_call",
    params: [
      {
        to: route.address,
        data: encodeFunctionData({
          abi: contract.abi,
          functionName: "readAcceptedRecord",
          args: [logs[0].args.end],
        }),
      },
      { blockHash, requireCanonical: true },
    ],
  });
  const [record, stored] = decodeFunctionResult({
    abi: contract.abi,
    functionName: "readAcceptedRecord",
    data,
  });
  assert.equal(stored, id);
  assert.equal(batchCommitment(logs[0].args.batches), record.batchCommitment);
  assert.equal(logs[0].args.batchCommitment, record.batchCommitment);
  assert.equal(record.proofConfigHash, logs[0].args.proofConfigHash);
  const anchorType = contract.abi.find((f) => f.name === "currentAnchor").outputs[0];
  const actual = keccak256(
    encodeAbiParameters(
      [...parseAbiParameters("bytes32,bytes32,bytes32,bytes32,bytes32"), anchorType],
      [
        keccak256(stringToHex("METIS_ACCEPTED_V1")),
        route.network,
        route.instance,
        record.batchCommitment,
        record.proofConfigHash,
        record.postAnchor,
      ],
    ),
  );
  assert.equal(actual, id);
  return { id, record, blockHash };
}

// The checked SSZ history path fixes the state root used by every account and slot proof.
export async function requestAcceptedFinalityEvidence(
  routePath,
  dir,
  id,
  checkpoint,
  registration,
  auth,
  history,
  blockHash,
) {
  const route = json(routePath);
  const client = createPublicClient({ transport: http(route.execution) });
  const rules = checkHistoryCheckpoint({ id: checkpoint, registration }, route, auth);
  const { record } = await readAcceptedRecord(route, id, blockHash);
  // A recent registration can leave the local head while the SSZ history
  // is being built. Recheck the pinned ID on the proof reader itself.
  await waitForRegistration(
    client,
    { address: route.registry, abi: abi("HistoryRegistry") },
    checkpoint,
    rules.version,
  );
  assert.equal(
    (
      await client.readContract({
        address: route.address,
        abi: abi("L1Settlement"),
        functionName: "historyRegistry",
      })
    ).toLowerCase(),
    route.registry.toLowerCase(),
  );
  const height = record.postAnchor.consensusHeight;
  const positions = acceptedSlots(height);
  const slots = [...positions.config, ...positions.record];
  const getProof = (address, slots) =>
    client.request({
      method: "eth_getProof",
      params: [address, slots, { blockHash, requireCanonical: true }],
    });
  const Proxy = await getProof(route.address, slots);
  const evidence = { History: history, Height: height, Proxy };
  const target = file(dir, id, checkpoint);
  mkdirSync(dir, { recursive: true });
  const regPath = join(dir, checkpoint + ".registration.json");
  const staging = mkdtempSync(join(dir, ".request-"));
  const inputReg = join(staging, "registration.json");
  write(inputReg, registration);
  let verified;
  try {
    const candidate = join(staging, "evidence.json");
    writeFileSync(candidate, stringifyProtocolJSON(evidence));
    verified = parseProtocolJSON(
      execFileSync(
        ...checkpointRecoveryCommand([
          "verify-accepted",
          "--registration",
          inputReg,
          "--checkpoint-id",
          checkpoint,
          ...checkpointRuleFlags(rules),
          "--route",
          routePath,
          "--accepted-id",
          id,
          "--accepted-evidence",
          candidate,
        ]),
        { encoding: "utf8" },
      ),
    );
    renameSync(candidate, target);
    renameSync(inputReg, regPath);
  } finally {
    rmSync(staging, { recursive: true, force: true });
  }
  return { acceptedID: id, checkpoint, verified };
}
export function getAcceptedFinalityEvidence(dir, id, checkpoint) {
  const p = file(dir, id, checkpoint);
  return {
    acceptedID: id,
    checkpoint,
    registry: json(join(dir, checkpoint + ".registry.json")),
    registration: json(join(dir, checkpoint + ".registration.json")),
    evidence: json(p),
  };
}
if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const [op, ...args] = process.argv.slice(2);
  let result;
  if (op === "read" && args.length === 3)
    result = await readAcceptedRecord(json(args[0]), args[1], args[2]);
  else if (op === "get" && args.length === 3) result = getAcceptedFinalityEvidence(...args);
  else if (op === "request" && args.length === 8)
    result = await requestAcceptedFinalityEvidence(
      ...args.slice(0, 4),
      json(args[4]),
      json(args[5]),
      json(args[6]),
      args[7],
    );
  else
    throw Error(
      "read ROUTE ID BLOCK_HASH | request ROUTE DIR ID CHECKPOINT REGISTRATION AUTHORITY HISTORY BLOCK_HASH | get DIR ID CHECKPOINT",
    );
  console.log(stringifyProtocolJSON(result));
}
