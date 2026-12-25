// Extract one signed local bridge run. Check both deployments and the on-chain
// proof digests independently of the SDK and the compiled Solidity ABIs.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { concatHex, keccak256, stringToHex, toHex } from "viem";
import { emit } from "./reference.mjs";

const [kind, work] = process.argv.slice(2);
const load = (name) =>
  JSON.parse(readFileSync(join(work, name + ".json")), (_, value, context) =>
    typeof value === "number" && !Number.isSafeInteger(value) ? BigInt(context.source) : value,
  );
const word = (n) => toHex(BigInt(n), { size: 32 });
const tag = (name) => keccak256(stringToHex("METIS_" + name + "_V1"));
const encode = (...words) => concatHex(words.map(word));
const hash = (...words) => keccak256(encode(...words));
const { ChainID, Instance, ExecutionGenesisHeight, GenericBridge: b } = load("source/manifest");
const { genesisHash } = load("route");
const { SystemAddresses: system } = JSON.parse(
  readFileSync(new URL("../../protocol/v1.json", import.meta.url)),
);
const { enable, initial, rootVector, ...delivery } = load("cache-vector");
const logs = (name) => load(name + ".receipts").flatMap((e) => e.Receipt.logs);
const event = (signature) => keccak256(stringToHex(signature));
const binding = ({ Account, CodeHash }) => [Account, CodeHash];
if (kind === "bootstrap") {
  const { acceptedID } = load("first.accepted");
  const claimedOrigin = "0x" + enable.slice(10, 74);
  assert.equal("0x" + enable.slice(74, 138), acceptedID);
  const match = logs("activate").filter(
    ({ address, topics: [sig, origin, id] }) =>
      address === system.L2Outbox &&
      sig === event("BootstrapVerified(bytes32,bytes32,uint64)") &&
      origin === claimedOrigin &&
      id === acceptedID,
  );
  assert.equal(match.length, 1);
  assert.equal(match[0].data, initial.slice(0, 66));
  const deployment = encode(
    b.OutboxOwner,
    ChainID,
    Instance,
    b.L1ChainID,
    genesisHash,
    b.L2OutboxInstanceID,
    b.L2BridgeVersion,
    1,
    b.MaxTargetGas,
    b.MaxDataBytes,
    b.EpochCapacity,
    ExecutionGenesisHeight ?? 0,
    b.FixedFeeWei,
    ...binding(b.Settlement),
    Instance,
    b.SettlementInstance,
    ...binding(b.Receiver),
    b.Escrow.Account,
  );
  emit({ acceptedID, calldata: enable, origin: initial, deployment });
} else if (kind === "cache") {
  const d = [
    b.L1ChainID,
    genesisHash,
    ChainID,
    Instance,
    b.L1OutboxInstanceID,
    b.L1BridgeVersion,
    0,
  ];
  assert.equal(
    delivery.deployment,
    encode(b.DispatcherOwner, ...d, ...binding(b.Hub), b.EpochCapacity, b.Escrow.Account),
  );
  const { identity: r, proofHash, id } = rootVector;
  assert.equal(r.sourceDomain, hash(tag("SOURCE_DOMAIN"), ...d));
  assert.equal(
    id,
    hash(tag("ROOT_IDENTITY"), r.sourceDomain, b.EpochCapacity, r.rootGlobalCount, r.root),
  );
  assert.equal(delivery.messageID, load("bridge-result").e2mMessage);
  const receipt = logs("deliver-l2").filter(
    ({ address, transactionHash }) =>
      address === system.L2BridgeDispatcher && transactionHash === delivery.transactionHash,
  );
  assert(
    receipt.some(
      ({ topics: [sig, count, root], data }) =>
        sig === event("RootAuthenticated(uint64,bytes32,bytes32)") &&
        count === word(r.rootGlobalCount) &&
        root === r.root &&
        data === proofHash,
    ),
  );
  assert(
    receipt.some(
      ({ topics: [sig, message] }) =>
        sig === event("MessageExecuted(bytes32)") && message === delivery.messageID,
    ),
  );
  emit({ ...delivery, slot: hash(delivery.messageID, 0), rootVector });
} else throw Error("expected cache or bootstrap and the settlement working directory");
