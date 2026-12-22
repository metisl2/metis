// Build the SSZ sidecar from the current independent ML-DSA signature input.
import { createHash } from "node:crypto";
import { emit, keccak, readVector, uintLE } from "./reference.mjs";
const pop = readVector("native-signatures.json").proofOfPossession;
const raw = (value) => Buffer.from(value.slice(2), "hex");
const hex = (value) => "0x" + value.toString("hex");
const sha = (value) => createHash("sha256").update(value).digest();
const domain = (label) => Buffer.from(label.padEnd(32, "\0"));
const commit = (proof) =>
  "0x" + keccak(Buffer.concat([domain("METIS_KEY_REVEAL_POP"), uintLE(proof.length, 4), proof]));
const network = Buffer.alloc(32);
network[31] = 1;
const algorithm = uintLE(pop.algorithm, 2);
const key = raw(pop.publicKey);
const proof = raw(pop.proof);
const keyID = "0x" + keccak(Buffer.concat([domain("METIS_KEY_ID"), network, algorithm, key]));
const popCommitment = commit(proof);
const reveal = Buffer.concat([
  uintLE(0x0807060504030201n, 8),
  algorithm,
  raw(keyID),
  raw(popCommitment),
]);
const offset = reveal.length + 8;
const header = Buffer.concat([reveal, uintLE(offset, 4), uintLE(offset + key.length, 4)]);
// Empty transactions and a contiguous list of distinct sequence numbers.
// The 17th commitment extends the same input beyond the SSZ list bound.
const candidate = Buffer.concat([
  uintLE(8, 4),
  uintLE(8, 4),
  ...Array.from({ length: 17 }, (_, i) => Buffer.concat([uintLE(i + 1, 8), reveal.subarray(8)])),
]);
emit({
  signatureFixture: "native-signatures.json#proofOfPossession",
  network: hex(network),
  keyID,
  popCommitment,
  emptyPoPCommitment: commit(Buffer.alloc(0)),
  revealSSZ: hex(reveal),
  candidate17SSZ: hex(candidate),
  sidecarHeaderSSZ: hex(header),
  sidecarSHA256: hex(sha(Buffer.concat([header, key, proof]))),
  requestsHash: hex(sha(sha(Buffer.concat([Buffer.of(0x72), reveal])))),
  faultLocatorSSZ: "0x0f07",
});
