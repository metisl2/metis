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
const keyRecordID = keyID(genesis.Instance, algorithm, key);
const enrolled = genesis.Validator;
const id = keyID(genesis.Instance, enrolled.Algorithm, raw(enrolled.Key));
const digest = keccak(
  Buffer.concat([
    domain("METIS_GENESIS_ROLE_POP"),
    raw(genesis.Instance),
    uintLE(1, 1),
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
    keyID: keyRecordID,
    ssz: hex(Buffer.concat([uintLE(algorithm, 2), raw(keyRecordID)])),
    root: hex(pair(uintLE(algorithm, 32), raw(keyRecordID))),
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
