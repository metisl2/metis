// Independent SSZ and Keccak encoding of two connected State tasks.
// Their block IDs, replay and authentication folds come from the signed
// recovery history. The anchors and backend-specific digests are test inputs.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { gunzipSync } from "node:zlib";
import { encodeAbiParameters } from "viem";
import { emit, keccak, readVector, uintLE } from "./reference.mjs";

const { values } = readVector("da/signature-public-values.json");
const { Steps } = JSON.parse(
  gunzipSync(
    readFileSync(new URL("../requests/TestMaximumRecoveryRecords.json.gz", import.meta.url)),
  ),
);
const field = (value) => Buffer.alloc(32, value);
const raw = (hex) => Buffer.from(hex.slice(2), "hex");
const hex = (value) => "0x" + value.toString("hex");
const hash = (...terms) => Buffer.from(keccak(Buffer.concat(terms)), "hex");
const domain = (label) => hash(Buffer.from(label));
const be = (value, width) => uintLE(value, width).reverse();
const network = raw(values.NetworkInstanceID);
const settlement = field(2);
const version = values.ProtocolVersion;
const schedule = hash(
  raw(
    encodeAbiParameters(
      [
        { type: "bytes32" },
        { type: "uint32" },
        {
          type: "tuple[]",
          components: [{ type: "uint64" }, { type: "uint32" }],
        },
      ],
      [hex(domain("METIS_SOURCE_PROFILE_SCHEDULE_V1")), version, []],
    ),
  ),
);

// Parent.BlockID starts after the 68-byte Open prefix and three uint64s.
const parent = (step) => raw(step.Record).subarray(92, 124);
assert.equal(hex(parent(Steps[0])), values.ParentBlockID);
const blocks = [parent(Steps[0]), parent(Steps[3]), raw(values.LastBlockID)];
const anchors = [field(4), field(5), field(6)];
const folds = [
  hash(domain("METIS_AUTH_LIST"), network, be(version, 4), be(1, 8), be(6, 8), blocks[0]),
];
const replay = [hash(domain("METIS_REPLAY_INIT_V1"), network, be(1, 8), be(6, 8), blocks[0])];

// Project the V1 SSZ Record onto ReplayRecord. The signed winner is dynamic.
// Keep its fixed Bid and Descriptor, drop the signature offset and signature.
// The only remaining offsets point to OriginalInput and ResultBody.
function unsignedRecord(record) {
  const winner = record.readUInt32LE(324);
  const input = record.readUInt32LE(408);
  const body = record.readUInt32LE(412);
  const signature = record.readUInt32LE(601);
  assert.equal(winner, 613);
  assert.equal(record.readUInt32LE(winner + 144), 192);
  const fixed = 324 + 144 + 44 + 80 + 4 + 4 + 185;
  return Buffer.concat([
    record.subarray(0, 324), // Open
    record.subarray(winner, winner + 144), // Bid
    record.subarray(winner + 148, winner + 192), // Descriptor
    record.subarray(328, 408), // Selection
    uintLE(fixed, 4),
    uintLE(fixed + body - input, 4),
    record.subarray(416, 601), // ResultHeader
    record.subarray(input, signature), // OriginalInput and ResultBody
  ]);
}

let encodedLength = 8; // Segment stream extent and empty public-key dictionary.
for (const [i, { Record, AuthStatementRoots: roots }] of Steps.entries()) {
  folds.push(hash(folds[i], be(i + 1, 8), Buffer.of(roots.length), ...roots.map(raw)));
  const record = unsignedRecord(raw(Record));
  const recordHash = hash(
    domain("METIS_REPLAY_RECORD_V1"),
    be(i + 1, 8),
    be(record.length, 4),
    record,
  );
  replay.push(hash(domain("METIS_REPLAY_STEP_V1"), replay[i], recordHash));
  encodedLength += 22 + 4 + record.length; // One NONE segment per record.
}
assert.equal(hex(folds[6]), values.AuthListCommitment);

// OP v1.13.2 group encoding without headers and full KZG commitments give
// this root for the 16 Blobs. TestStateShardConnection rebuilds it in Go.
// The first and last execution times are LE64 in Open at [244,252).
const time = (step) => be(raw(step.Record).readBigUInt64LE(244), 8);
const manifest = Buffer.concat([
  network,
  Buffer.alloc(20),
  be(1, 4),
  be(encodedLength, 8),
  folds[6],
  be(1, 8),
  be(6, 8),
  time(Steps[0]),
  time(Steps[5]),
  blocks[0],
  blocks[2],
  replay[6],
  raw("0x30d530c9001f46dd1710aae4b7ef83cff42e702a9ddcb8471d517ba388add92f"),
]);
assert.equal(manifest.length, 256);
const batch = hash(
  domain("METIS_BATCH_V2"),
  hash(domain("METIS_BATCH_METADATA_V1"), manifest.subarray(0, 224)),
  manifest.subarray(224),
);

// Anchor facts are supplied independently of the task statements. Reorder
// and deduplicate equal slots before computing both shard and Batch digests.
const facts = readVector("da/history-facts.json");
const ethereumGenesis = raw(facts.EthereumGenesis);
function factsDigest(anchors, metis = network) {
  const unique = new Map();
  for (const fact of anchors) {
    if (unique.has(fact.Slot)) assert.deepEqual(unique.get(fact.Slot), fact);
    unique.set(fact.Slot, fact);
  }
  const ordered = [...unique.values()].sort((a, b) => a.Slot - b.Slot);
  return hash(
    domain("METIS_HISTORY_FACTS_V1"),
    metis,
    ethereumGenesis,
    Buffer.of(1),
    be(ordered.length, 8),
    ...ordered.flatMap((f) => [be(f.Slot, 8), raw(f.BeaconRoot), raw(f.ExecutionHash)]),
  );
}
const allFacts = facts.Batches.flatMap((entry) => entry.Facts);
assert.equal(hex(factsDigest(allFacts, raw(facts.Network))), facts.Union);

function child(i, change) {
  const start = 3 * i + 1;
  const end = 3 * (i + 1);
  const [program, vk, format] = [7, 8, 9].map((n) => field(n + i * 3));
  const shard = facts.Batches[i];
  assert.equal(hex(factsDigest(shard.Facts, raw(facts.Network))), shard.Authentication);
  const statement = Buffer.concat([
    anchors[i + 1],
    folds[start - 1],
    folds[end],
    replay[start - 1],
    replay[end],
    ...[13, 14].map((n) => field(n + i * 3)),
    factsDigest(shard.Facts),
    schedule,
  ]);
  if (change !== undefined) statement[32 * change] ^= 1;
  const inputs = Buffer.concat([
    network,
    settlement,
    uintLE(version, 4),
    uintLE(start, 8),
    uintLE(end, 8),
    blocks[i],
    blocks[i + 1],
    anchors[i],
    batch,
    field(0),
    hash(domain("METIS_STATE_STATEMENT_V1"), statement),
    uintLE(280, 4),
  ]);
  const input = hash(domain("METIS_PROVER_INPUT_V1"), vk, format, inputs);
  const task = hash(domain("METIS_TASK_ID_V1"), Buffer.of(4), program, input);
  return {
    program: hex(program),
    vk: hex(vk),
    format: hex(format),
    taskID: hex(task),
    inputs: hex(inputs),
    statement: hex(statement),
    facts: shard.Facts,
  };
}

// Recompute the statement and approved TaskID after every change. The
// intended rejection is a broken fold, independently of task identity.
const disconnected = [
  ["auth initial", 0, 1],
  ["auth join", 1, 1],
  ["auth terminal", 1, 2],
  ["replay initial", 0, 3],
  ["replay join", 1, 3],
  ["replay terminal", 1, 4],
  ["history facts", 1, 7],
].map(([name, index, word]) => {
  const { statement, taskID } = child(index, word);
  return { name, index, statement, taskID };
});

emit({
  network: hex(network),
  ethereumGenesis: hex(ethereumGenesis),
  authentication: hex(factsDigest(allFacts)),
  settlement: hex(settlement),
  protocolVersion: version,
  startHeight: 1,
  endHeight: 6,
  parentBlockID: hex(blocks[0]),
  lastBlockID: hex(blocks[2]),
  parentAnchor: hex(anchors[0]),
  postAnchor: hex(anchors[2]),
  manifest: hex(manifest),
  batchID: hex(batch),
  schedule: hex(schedule),
  authListCommitment: hex(folds[6]),
  replayCommitment: hex(replay[6]),
  children: [child(0), child(1)],
  disconnected,
});
