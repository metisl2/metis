import { readFileSync } from "node:fs";
import { emit, keccak, pair, uintLE } from "./reference.mjs";

const registry = JSON.parse(readFileSync("protocol/signature-policy.json"));
const profile = JSON.parse(readFileSync("genesis/profile.json")).ProtocolProfileID;
const genesis = JSON.parse(readFileSync("spec/genesis/manifest.json"));
const raw = (hex) => Buffer.from(hex.slice(2), "hex");
const hex = (bytes) => "0x" + bytes.toString("hex");
const domain = (label) => Buffer.concat([Buffer.from(label), Buffer.alloc(32 - label.length)]);
const keyID = (network, algorithm, key) =>
  "0x" + keccak(Buffer.concat([domain("METIS_KEY_ID"), raw(network), uintLE(algorithm, 2), key]));

const algorithm = 258;
const key = Buffer.from([0xaa, 0xbb]);
let keyRoot = Buffer.concat([key, Buffer.alloc(32 - key.length)]);
let empty = Buffer.alloc(32);
for (let leaves = 256; leaves > 1; leaves /= 2) {
  keyRoot = pair(keyRoot, empty);
  empty = pair(empty, empty);
}
const parts = [
  Buffer.from([0xa1]),
  Buffer.from([0xb2, 0, 0xc3]),
  Buffer.from([0xd4, 0xe5]),
  Buffer.from([0xf6]),
];
const enrolled = genesis.Validator;
const id = keyID(genesis.Instance, enrolled.Algorithm, raw(enrolled.Key));
const digest = keccak(
  Buffer.concat([
    domain("METIS_GENESIS_ROLE_POP"),
    raw(genesis.Instance),
    uintLE(0, 8),
    Buffer.alloc(20),
    raw(enrolled.Beneficiary),
    raw(id),
  ]),
);
emit({
  keyRecord: {
    network: genesis.Instance,
    algorithm,
    publicKey: hex(key),
    keyID: keyID(genesis.Instance, algorithm, key),
    ssz: hex(Buffer.concat([uintLE(algorithm, 2), uintLE(6, 4), key])),
    root: hex(pair(uintLE(algorithm, 32), pair(keyRoot, uintLE(key.length, 32)))),
  },
  rawSignatures: {
    values: parts.map(hex),
    framed: hex(
      Buffer.concat([
        Buffer.from([parts.length]),
        ...parts.flatMap((part) => [uintLE(part.length, 4), part]),
      ]),
    ),
  },
  proofOfPossession: {
    profile,
    algorithm: enrolled.Algorithm,
    publicKey: enrolled.Key,
    keyID: id,
    digest: "0x" + digest,
    proof: enrolled.ProofOfPossession,
    proofBytes: registry.algorithms[enrolled.Algorithm].proofOfPossessionBytes,
  },
});
