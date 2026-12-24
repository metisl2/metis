import { createMPTFromProof, createMerkleProof } from "@ethereumjs/mpt";
import {
  encodeAbiParameters,
  fromRlp,
  hexToBytes,
  keccak256,
  isHash,
  parseAbiParameters,
  toHex,
  type Address,
  type Hash,
  type Hex,
} from "viem";
import { bridgeTreeSlot, validateRootIdentity, type RootIdentity } from "./bridge.ts";

export function outboxRootSlot(domain: Hash, epoch: bigint): Hash {
  return keccak256(
    encodeAbiParameters(parseAbiParameters("uint64,uint256"), [
      epoch,
      BigInt.asUintN(256, BigInt(bridgeTreeSlot(domain)) + 1n),
    ]),
  );
}
export function storageTail(first: readonly Hex[], next: readonly Hex[]) {
  if (!first.length || !next.length || first[0] !== next[0])
    throw Error("missing shared storage root");
  return next.slice(1);
}

/** Open the exact ordered wire proof expected by the Solidity secure trie. */
async function open(root: Hash, key: Hex, nodes: readonly Hex[]) {
  if (!nodes.length || nodes.length > 65 || nodes.some((n) => (n.length - 2) / 2 > 17 * 33 + 3))
    throw Error("invalid MPT proof extent");
  const trie = await createMPTFromProof(
    nodes.map((n) => hexToBytes(n)),
    { root: hexToBytes(root) },
  );
  const keyHash = hexToBytes(keccak256(key));
  const value = await trie.get(keyHash, true);
  if (!value) throw Error("missing historical Outbox trie value");
  const canonical = (await createMerkleProof(trie, keyHash)).filter(
    (node, i) => i === 0 || node.length >= 32,
  );
  if (canonical.length !== nodes.length || canonical.some((node, i) => toHex(node) !== nodes[i]))
    throw Error("noncanonical Outbox MPT path");
  return fromRlp(toHex(value), "hex");
}
export async function accountStorageRoot(
  stateRoot: Hash,
  outbox: Address,
  codeHash: Hash,
  account: readonly Hex[],
) {
  const fields = await open(stateRoot, outbox, account);
  if (
    !Array.isArray(fields) ||
    fields.length !== 4 ||
    fields[3] !== codeHash ||
    typeof fields[2] !== "string" ||
    !isHash(fields[2])
  )
    throw Error("historical Outbox account mismatch");
  return fields[2];
}
export async function verifyOutboxOpening(
  stateRoot: Hash,
  outbox: Address,
  codeHash: Hash,
  r: RootIdentity,
  account: readonly Hex[],
  counts: readonly Hex[],
  roots: readonly Hex[],
) {
  validateRootIdentity(r);
  const storageRoot = await accountStorageRoot(stateRoot, outbox, codeHash, account);
  const slot = await open(storageRoot, bridgeTreeSlot(r.sourceDomain), counts);
  if (typeof slot !== "string") throw Error("invalid historical Outbox count");
  const packed = BigInt(slot),
    capacity = BigInt.asUintN(64, packed),
    count = BigInt.asUintN(64, packed >> 64n);
  const sealed = count !== r.rootGlobalCount;
  if (
    packed >> 128n ||
    capacity !== r.epochCapacity ||
    count < r.rootGlobalCount ||
    (sealed && r.epochCount !== capacity)
  )
    throw Error("historical Outbox count mismatch");
  const opened = await open(storageRoot, outboxRootSlot(r.sourceDomain, r.epoch), [
    counts[0],
    ...roots,
  ]);
  if (typeof opened !== "string" || BigInt(opened) !== BigInt(r.root))
    throw Error("historical Outbox root mismatch");
}
