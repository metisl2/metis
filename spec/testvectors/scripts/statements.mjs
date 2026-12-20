// Independent fixed-width SSZ and statement-domain commitments. History facts
// and historical signer context are opaque child-program digests in this test.
import assert from "node:assert/strict";
import { emit, keccak, readVector, uintLE } from "./reference.mjs";

const raw = (value) => Buffer.from(value.replace(/^0x/, ""), "hex");
const hex = (bytes) => "0x" + bytes.toString("hex");
const hash = (...parts) => Buffer.from(keccak(Buffer.concat(parts)), "hex");
const domain = (label) => hash(Buffer.from(label));
const word = (bytes, i) => bytes.subarray(i * 32, (i + 1) * 32);

const { values, contextID, journal } = readVector("da/signature-public-values.json");
const { children, schedule } = readVector("da/state-shards.json");
const history = readVector("da/history-checkpoint.json");
const range = readVector("da/current-range.json");
const manifest = raw(range.manifest);
const publicValues = raw(range.publicValues);
assert.equal(manifest.length, 256);
const codecAndLength = word(manifest, 1);
assert.deepEqual(codecAndLength.subarray(0, 20), Buffer.alloc(20));
assert.equal(codecAndLength.readBigUInt64BE(24), BigInt(raw(range.stream).length));
assert.equal(publicValues.length, 896);
assert.equal(
  hex(word(publicValues, 2)),
  readVector("da/settlement-config.json").prefixes[0].proofConfigHash,
);
assert.equal(hex(word(publicValues, 7)), history.CheckpointID);
// [64,96) is the approved proof configuration. [96,128) must match the
// prefix committed by each State shard. Parent and post start at 256 and 576.
assert.equal(hex(word(publicValues, 3)), schedule);
assert.equal(hex(word(publicValues, 9)), hex(word(manifest, 4)));
assert.equal(hex(word(publicValues, 19)), hex(word(manifest, 5)));
assert.equal(
  hex(
    hash(
      domain("METIS_ACCEPTED_V1"),
      word(publicValues, 0),
      word(publicValues, 1),
      raw(range.batchCommitment),
      word(publicValues, 2),
      publicValues.subarray(576),
    ),
  ),
  range.acceptedID,
);
assert.equal(
  hex(
    hash(
      domain("METIS_BATCH_V2"),
      hash(domain("METIS_BATCH_METADATA_V1"), manifest.subarray(0, 224)),
      manifest.subarray(224),
    ),
  ),
  range.batchID,
);
const uintWord = (n) => Buffer.concat([Buffer.alloc(24), uintLE(n, 8).reverse()]);
assert.equal(
  hex(hash(domain("METIS_BATCHES_V2"), uintWord(1), raw(range.batchID))),
  range.batchCommitment,
);
assert.equal(hex(word(publicValues, 4)), range.batchCommitment);
assert.equal(hex(word(publicValues, 5)), range.replayCommitment);
assert.equal(hex(word(manifest, 6)), range.replayCommitment);
assert.equal(hex(word(manifest, 3)), range.range);
assert.equal(hex(word(publicValues, 6)), range.rangePublicationCommitment);
assert.equal(
  hex(
    hash(
      domain("METIS_RANGE_PUBLICATION_V1"),
      word(manifest, 3),
      uintWord(96),
      uintWord(1),
      uintWord(1),
    ),
  ),
  range.rangePublicationCommitment,
);
assert.equal(hex(hash(domain("METIS_SIGNATURE_CONTEXT_V1"), raw(journal))), contextID);

function vector(kind, label, version, fields) {
  const prefix = version === null ? [] : [uintLE(version, 4)];
  const bytes = Buffer.concat([...prefix, ...fields]);
  const invalid = [];
  const add = (reason, ssz) => invalid.push({ reason, ssz: hex(ssz) });
  if (version !== null) {
    // Nonzero History versions are decoded before the program checks its approved rules.
    for (const bad of kind === 6 ? [0] : [0, 2]) {
      add(bad ? "unknownVersion" : "zeroVersion", Buffer.concat([uintLE(bad, 4), ...fields]));
    }
  }
  const missing = Buffer.from(bytes);
  const offset = version === null ? 0 : bytes.length - 32;
  missing.fill(0, offset, offset + 32);
  add("missingField", missing);
  add("suffix", Buffer.concat([bytes, Buffer.of(0)]));
  return {
    kind,
    domain: label,
    ssz: hex(bytes),
    commitment: hex(hash(domain(label), bytes)),
    invalid,
  };
}

// The same span has different commitments under leaf and recursive programs.
const signature = [
  word(raw(children[0].statement), 1),
  raw(values.AuthListCommitment),
  domain("test historical signer context"),
];
assert.equal(hex(word(raw(children[1].statement), 2)), values.AuthListCommitment);
// Fixed SSZ section: kind, three verifier identities, two LE32 offsets.
// Use the development proof bytes so the artifact is independently reproducible.
const artifact = Buffer.concat([
  Buffer.of(2),
  domain("test aggregation program"),
  domain("test verification key"),
  domain("test proof format"),
  uintLE(105, 4),
  uintLE(105 + publicValues.length, 4),
  publicValues,
  hash(publicValues),
]);
emit({
  signatureContextID: contextID,
  settlementArtifact: {
    ssz: hex(artifact),
    artifactID: hex(hash(domain("METIS_PROOF_ARTIFACT_V1"), artifact)),
  },
  vectors: [
    vector(1, "METIS_SIGNATURE_LEAF_V1", values.SignatureProofVersion, signature),
    vector(2, "METIS_SIGNATURE_RECURSIVE_V1", values.SignatureProofVersion, signature),
    vector(5, "METIS_DA_STATEMENT_V2", codecAndLength.readUInt32BE(20), [
      raw(range.batchID),
      word(manifest, 6),
      word(manifest, 2),
      word(manifest, 7),
    ]),
    vector(6, "METIS_HISTORY_STATEMENT_V1", history.HistoryVersion, [
      raw(history.Network),
      raw(history.Instance),
      raw(history.CheckpointID),
      domain("test authenticated Ethereum facts"),
    ]),
    vector(7, "METIS_SETTLEMENT_STATEMENT_V2", null, [word(publicValues, 2), hash(publicValues)]),
  ],
});
