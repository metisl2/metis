// Deterministic Ethereum trie fixtures for the remote storage boundaries.
// The entries use the actual raw Solidity slots and Ethereum account RLP.
import { createMPT, createMerkleProof } from "@ethereumjs/mpt";
import { readFileSync } from "node:fs";
import {
  encodeAbiParameters,
  parseAbiParameters,
  keccak256,
  stringToHex,
  toRlp,
  toHex,
  hexToBytes,
  concatHex,
} from "viem";
import assert from "node:assert/strict";

const encode = (types, ...args) => encodeAbiParameters(parseAbiParameters(types), args);
const word = (n) => toHex(BigInt(n), { size: 32 });
const address = (n) => toHex(BigInt(n), { size: 20 });
const key = (h) => hexToBytes(keccak256(h));
const slot = (k, p) => keccak256(encode("uint256,uint256", BigInt(k), BigInt(p)));
const v = JSON.parse(
  readFileSync(new URL("../spec/testvectors/bridge/generic.json", import.meta.url)),
)[0];
const S = v.sourceDomain;
const messageID = keccak256(
  encode(
    "bytes32,bytes32,uint64,address,uint8,bytes",
    keccak256(stringToHex("METIS_MESSAGE_ID_V1")),
    S,
    1n,
    v.message.sourceSender,
    2,
    v.payload,
  ),
);
const root = keccak256(concatHex([keccak256(concatHex([word(1), messageID])), word(3)]));
const tree = slot(S, 0);
const network = word(4),
  instance = word(51);
const record = [10, 11, 17, 13, 14, 42, 16, 17, 1, S, root, 3].map(word);
const acceptedID = keccak256(
  concatHex([keccak256(stringToHex("METIS_ACCEPTED_V1")), network, instance, ...record]),
);

const header = 3n + (4n << 64n);
const settlementSlots = [5, 6, ...record.map((_, i) => BigInt(slot(17, 12)) + BigInt(i))].map(word);
const state = await createMPT();
const proof = async (t, k) =>
  (await createMerkleProof(t, key(k)))
    .filter((b, i) => i === 0 || b.length >= 32)
    .map((b) => toHex(b));
async function account(num, slots, values) {
  const storage = await createMPT();
  for (const [i, s] of slots.entries()) {
    const n = BigInt(values[i]);
    if (n) await storage.put(key(s), hexToBytes(toRlp(toHex(n))));
  }
  const who = address(num),
    code = keccak256(toHex(num));
  const storageRoot = toHex(storage.root());
  await state.put(key(who), hexToBytes(toRlp(["0x01", "0x", storageRoot, code])));
  const paths = await Promise.all(slots.map((s) => proof(storage, s)));
  const compressed = paths.map((p, i) => {
    assert.equal(p[0], paths[0][0]);
    return i ? p.slice(1) : p;
  });
  return { who, code, storageRoot, slots, paths, compressed };
}
const hub = await account(
  41,
  [tree, slot(0, BigInt(tree) + 1n), slot(1, BigInt(tree) + 1n)],
  [header, root, word(4)],
);
const settlement = await account(42, settlementSlots, [network, instance, ...record]);
const dispatcher = await account(43, [slot(messageID, 0), slot(S, 2)], [0x2a03, 1]);
for (const a of [hub, settlement, dispatcher]) a.account = await proof(state, a.who);
const originID = keccak256(
  encode(
    "bytes32,bytes32,bytes32,uint64,bytes32,bytes32,uint64",
    stringToHex("METIS_L1_ORIGIN", { size: 32 }),
    word(2),
    word(6),
    80n,
    word(81),
    toHex(state.root()),
    82n,
  ),
);
const [head, tail] = hub.compressed;
const applied = encode("bytes32,bytes[],bytes[],bytes[]", originID, hub.account, head, tail);
const historical = encode(
  "uint64,bytes32,bytes[],bytes[],bytes[]",
  17n,
  acceptedID,
  hub.account,
  head,
  tail,
);
const exact = encode("uint64,bytes32", 17n, acceptedID);
const bootstrap = encode("bytes[],bytes[][]", settlement.account, settlement.compressed);
console.log(
  JSON.stringify(
    {
      stateRoot: toHex(state.root()),
      hub,
      settlement,
      dispatcher,
      source: S,
      root,
      messageID,
      originID,
      network,
      instance,
      record: concatHex(record),
      acceptedID,
      bootstrap,
      applied,
      historical,
      exact,
    },
    null,
    2,
  ),
);
