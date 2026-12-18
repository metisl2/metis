// Open one Generic message using its historical evidence or a certified dispatcher root.
import { implementationSlot } from "../da/accepted-layout.mjs";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  concatHex,
  createPublicClient,
  decodeFunctionResult,
  encodeFunctionData,
  http,
  keccak256,
  toHex,
  zeroHash,
} from "viem";
import { outboxRootSlot } from "@metisl2/sdk/outbox-opening";
import { bridgeLeaf, bridgeRootIdentityID, bridgeTreeSlot } from "@metisl2/sdk/bridge";
import { tileProof, verifyProof } from "@metisl2/sdk/imt";

const [file, direction, position, reference, evidenceID] = process.argv.slice(2);
const cached = reference === "cached";
if (
  !file ||
  !["e2m", "m2e"].includes(direction) ||
  !position ||
  !reference ||
  ((cached || direction === "m2e") && !evidenceID)
)
  throw Error(
    "usage: node tools/bridge/prepare-execution.mjs ROUTE e2m [INSTANCE_ID/]NONCE ORIGIN_ID | ROUTE m2e [INSTANCE_ID/]NONCE ACCEPTED_HEIGHT ACCEPTED_ID | ROUTE e2m|m2e [INSTANCE_ID/]NONCE cached SOURCE_BLOCK_HASH",
  );
const cfg = JSON.parse(readFileSync(file)),
  inbound = direction === "e2m";
const addresses = JSON.parse(
  readFileSync(new URL("../../genesis/profile.json", import.meta.url)),
).SystemAddresses;
const abi = (name) =>
  JSON.parse(
    readFileSync(
      new URL("../../contracts/out/" + name + ".sol/" + name + ".json", import.meta.url),
    ),
  ).abi;
const l1 = createPublicClient({ transport: http(cfg.l1RPC) }),
  l2 = createPublicClient({ transport: http(cfg.l2RPC) });
const target = inbound ? addresses.L2BridgeDispatcher : cfg.l1Dispatcher;
const source = inbound ? cfg.l1Hub : addresses.L2Outbox;
const sourceClient = inbound ? l1 : l2;
const sourceABI = abi(inbound ? "L1BridgeHub" : "L2Outbox");
const targetABI = abi(inbound ? "L2BridgeDispatcher" : "L1BridgeDispatcher");
let blockHash, stateRoot, accepted;
if (cached) {
  blockHash = evidenceID;
} else if (inbound) {
  const origin = await l2.readContract({
    address: addresses.L1Origin,
    abi: abi("L1Origin"),
    functionName: "getOrigin",
    args: [reference],
  });
  blockHash = origin.blockHash;
  stateRoot = origin.stateRoot;
} else {
  const [record, id] = await l1.readContract({
    address: cfg.settlement,
    abi: abi("L1Settlement"),
    functionName: "readAcceptedRecord",
    args: [BigInt(reference)],
  });
  assert.equal(id, evidenceID);
  accepted = record.postAnchor.outbox;
  assert(accepted.present);
  blockHash = record.postAnchor.executionBlockHash;
  stateRoot = record.postAnchor.executionStateRoot;
}
const block = await sourceClient.getBlock({ blockHash });
if (!cached) assert.equal(block.stateRoot, stateRoot);
const fixed = { blockHash, requireCanonical: true };
const at = async (functionName, args = []) => {
  const data = encodeFunctionData({ abi: sourceABI, functionName, args });
  const raw = await sourceClient.request({
    method: "eth_call",
    params: [{ to: source, data }, fixed],
  });
  return decodeFunctionResult({ abi: sourceABI, functionName, data: raw });
};
const parts = position.split("/");
assert(parts.length === 1 || parts.length === 2, "expected [INSTANCE_ID/]NONCE");
const active = await at("sourceDomain");
const instance = cfg.outboxInstances[direction].find((x) =>
  parts.length === 1 ? x.domain === active : x.id === parts[0],
);
assert(instance, "unconfigured Outbox instance");
const { domain } = instance;
const [currentRoot, count, capacity] = await at("checkpointFor", [domain]);
if (accepted) {
  const [activeRoot, activeCount] = await at("checkpoint");
  assert.equal(accepted.identity, active);
  assert.equal(accepted.root, activeRoot);
  assert.equal(accepted.count, activeCount);
}
const nonce = BigInt(parts.at(-1));
assert(capacity > 0n && capacity <= 1n << 32n && nonce >= 0n && nonce < count);
const epoch = nonce / capacity,
  start = epoch * capacity,
  index = nonce - start;
const sealed = epoch < (count - 1n) / capacity;
const epochCount = sealed ? capacity : count - start;
const root = sealed ? await at("sealedRoot", [domain, epoch]) : currentRoot;
const identity = {
  sourceDomain: domain,
  outboxInstanceId: instance.id,
  commitmentVersion: 1,
  epochCapacity: capacity,
  epoch,
  epochStartNonce: start,
  epochCount,
  rootGlobalCount: start + epochCount,
  root,
};
if (cached) {
  const [authenticated] = await (inbound ? l2 : l1).readContract({
    address: target,
    abi: targetABI,
    functionName: "authenticatedRoots",
    args: [bridgeRootIdentityID(identity)],
  });
  assert(authenticated, "source block root has not been authenticated by the dispatcher");
}
const event = sourceABI.find((x) => x.type === "event" && x.name === "MessageAppended");
const leaves = [];
let canonical;
// Read bounded log pages, accepting only the selected epoch's ordered prefix.
for (
  let from = BigInt(inbound ? cfg.l1HubFromBlock : (cfg.l2GenesisBlock ?? 0));
  from <= block.number;
  from += 1024n
) {
  const until = from + 1023n;
  const logs = await sourceClient.getLogs({
    address: source,
    event,
    args: { sourceDomain: domain },
    fromBlock: from,
    toBlock: until < block.number ? until : block.number,
    strict: true,
  });
  for (const log of logs) {
    const n = log.args.sourceNonce;
    if (n < start || n >= start + epochCount) continue;
    assert.equal(n, start + BigInt(leaves.length));
    const raw = log.args.envelope;
    leaves.push(bridgeLeaf(raw));
    if (n === nonce) canonical = raw;
  }
}
assert.equal(BigInt(leaves.length), epochCount);
const tiers = [leaves];
let row = leaves;
for (let level = 1; row.length >= 2; level++) {
  row = Array.from({ length: Math.floor(row.length / 2) }, (_, i) =>
    keccak256(concatHex([row[2 * i], row[2 * i + 1]])),
  );
  if (level % 8 === 0) tiers.push(row);
}
const aux = tileProof(epochCount, index, zeroHash, (level, tile) =>
  tiers[level / 8].slice(Number(tile) * 256, (Number(tile) + 1) * 256),
);
assert(verifyProof(root, leaves[Number(index)], epochCount, index, aux));

const countSlot = bridgeTreeSlot(domain);
const rootSlot = outboxRootSlot(domain, epoch, sealed);
const getProof = (address, slots) =>
  sourceClient.request({ method: "eth_getProof", params: [address, slots, fixed] });
let proof;
if (cached && inbound) {
  proof = {
    originIdentity: zeroHash,
    deployment: { proxyAccount: [], implementationSlot: [], implementationAccount: [] },
    tree: { count: [], root: [] },
  };
} else if (!cached && (inbound || sealed || active !== domain)) {
  const opening = await getProof(
    source,
    inbound ? [countSlot, rootSlot, implementationSlot] : [countSlot, rootSlot],
  );
  const slot = (key) => {
    const entry = opening.storageProof.find((x) => BigInt(x.key) === BigInt(key));
    assert(entry);
    return entry;
  };
  const tree = { count: slot(countSlot).proof, root: slot(rootSlot).proof };
  if (inbound) {
    const implementation = toHex(BigInt(slot(implementationSlot).value), { size: 20 });
    const impl = await getProof(implementation, []);
    proof = {
      originIdentity: reference,
      deployment: {
        proxyAccount: opening.accountProof,
        implementationSlot: slot(implementationSlot).proof,
        implementationAccount: impl.accountProof,
      },
      tree,
    };
  } else
    proof = {
      height: BigInt(reference),
      acceptedID: evidenceID,
      outboxAccount: opening.accountProof,
      tree,
    };
} else
  proof = {
    height: cached ? 0n : BigInt(reference),
    acceptedID: cached ? zeroHash : evidenceID,
    outboxAccount: [],
    tree: { count: [], root: [] },
  };
const data = encodeFunctionData({
  abi: targetABI,
  functionName: "execute",
  args: [identity, proof, canonical, aux],
});
console.log(JSON.stringify({ to: target, data, value: "0x0" }));
