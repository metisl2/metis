// Independent SSZ projection and Batch-local folds over the signed source archive.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { fileURLToPath } from "node:url";
import { publicRecord, compact, none, stream, unsignedRows } from "./compact.mjs";
import { emit, keccak, pair, uintLE } from "./reference.mjs";

const archive = fileURLToPath(new URL("../source-history.tar.gz", import.meta.url));
const read = (name) => execFileSync("tar", ["-xOzf", archive, name], { maxBuffer: 2 ** 22 });
const json = (name) => JSON.parse(read(name + ".json"));
const hex = (b) => "0x" + b.toString("hex");
const bytes = (h) => Buffer.from(h.slice(2), "hex");
const hash = (...fields) => Buffer.from(keccak(Buffer.concat(fields)), "hex");
const domain = (label) => hash(Buffer.from(label));
const object = (label) => Buffer.from(label.padEnd(32, "\0"));
const u = (n) => uintLE(n, 8);
const be = (n, width) => uintLE(n, width).reverse();
function tree(fields) {
  let row = Array.from({ length: 2 ** Math.ceil(Math.log2(fields.length)) }, (_, i) => {
    const b = Buffer.alloc(32);
    fields[i]?.copy(b);
    return b;
  });
  while (row.length !== 1)
    row = row.filter((_, i) => !(i % 2)).map((x, i) => pair(x, row[2 * i + 1]));
  return row[0];
}

const authority = json("authority");
const leaf = json("genesis_state").find((v) => v.Namespace === 9 && v.Key === "0x");
const version = bytes(leaf.Value).subarray(112, 144);
function anchor({ light, header }) {
  const b = light.data.finalized_header.beacon;
  const beacon = tree([
    u(b.slot),
    u(b.proposer_index),
    bytes(b.parent_root),
    bytes(b.state_root),
    bytes(b.body_root),
  ]);
  const origin = [
    u(header.number),
    u(header.timestamp),
    bytes(header.hash),
    bytes(header.stateRoot),
    bytes(authority.genesis),
    version,
  ];
  // These signed Gloas headers all have zero excess Blob gas.
  assert.equal(BigInt(header.excessBlobGas), 0n);
  const rest = [
    beacon,
    u(b.slot),
    uintLE(header.baseFeePerGas, 32),
    uintLE(1, 32),
    bytes(authority.lightClient.ForkVersion),
  ];
  const ssz = Buffer.concat([...origin, ...rest]);
  assert.equal(ssz.length, 252);
  return { root: hex(tree([tree(origin), ...rest])), ssz: hex(ssz) };
}
const anchors = [
  anchor(json("evidence")),
  anchor(json("1.history").Evidence),
  anchor(json("2.history").Evidence),
];
assert.equal(anchors[0].ssz, leaf.Value);
assert.equal(anchors[0].root, leaf.ValueRoot);
assert.deepEqual(anchors[1], anchor(json("1.alternate.history").Evidence));
const full = [1, 2, 3, 4, 5].map((height) => {
  const signed = read(height + ".ssz");
  return signed.subarray(signed.readUInt32LE(), signed.readUInt32LE(4));
});
const rows = full.map(publicRecord);
const records = rows.map((r, i) => {
  const part = (a, b) => r.subarray(a, b);
  const fields = (...offsets) => offsets.slice(1).map((end, j) => part(offsets[j], end));
  const height = i + 1;
  assert.equal(r.readBigUInt64LE(33), BigInt(height));
  assert.equal(r[32], [1, 2, 3, 1, 3][i]);
  const plan = hex(part(445, 477));
  const parent = anchors[[0, 1, 1, 1, 2][i]].root;
  const published = anchors[[1, 1, 1, 2, 2][i]].root;
  const applied = anchors[[0, 0, 0, 1, 1][i]].root;
  assert.equal(plan, anchors[i ? 2 : 1].root);
  const tail = r.length - r.readUInt32LE(189);
  const prefix = (prev, offset) => {
    const c = compact(r, prev);
    assert.equal(hex(c.subarray(offset, offset + 32)), plan);
    return hex(c.subarray(0, c.length - tail));
  };
  const recordHash = hex(hash(domain("METIS_REPLAY_RECORD_V1"), be(height, 8), be(r.length, 4), r));
  const header = tree(fields(0, 32, 33, 41, 49, 57, 89, 121, 153, 185));
  const block = hash(header, object("METIS_BLOCK_ID"));
  if (i < 4) assert.deepEqual(block, rows[i + 1].subarray(57, 89));
  const bid = tree(fields(522, 554, 586, 594, 602, 634, 666));
  const base = [part(0, 32), u(height), part(57, 89), part(317, 349), part(490, 498)];
  const auth = [
    tree([
      ...base,
      Buffer.of(2),
      part(586, 594),
      part(522, 554),
      hash(object("METIS_BID_ID"), bid),
      hash(bid, object("METIS_BID_SIGN")),
    ]),
    tree([
      ...base,
      Buffer.of(4),
      u(0),
      part(193, 225),
      block,
      hash(header, object("METIS_BLOCK_SIGN")),
    ]),
  ].map(hex);
  return {
    height,
    plan,
    parent,
    published,
    applied,
    recordHash,
    block: hex(block),
    auth,
    anchorBytes: plan === parent ? 0 : 252,
    first: prefix(null, 233),
    next: prefix(rows[i - 1], !i ? 233 : rows[i - 1][32] === 1 ? 81 : 49),
  };
});
function batch(start, end, cuts) {
  const r = rows[start - 1];
  const basis = [be(start, 8), be(end, 8), r.subarray(57, 89)];
  const network = r.subarray(0, 32);
  let replay = hash(domain("METIS_REPLAY_INIT_V1"), network, ...basis);
  let auth = hash(domain("METIS_AUTH_LIST"), network, be(1, 4), ...basis);
  const segments = [],
    frames = [];
  let parts = [],
    q = 0,
    expanded = 0;
  for (let h = start; h <= end; h++) {
    const i = h - 1,
      row = records[i];
    const c = compact(rows[i], parts.length ? rows[i - 1] : undefined);
    const input = row.anchorBytes ? bytes(anchors[i ? 2 : 1].ssz) : Buffer.alloc(0);
    parts.push(Buffer.concat([uintLE(c.length, 4), c, input]));
    q += 4 + c.length + input.length;
    expanded += 4 + full[i].length + input.length;
    replay = hash(domain("METIS_REPLAY_STEP_V1"), replay, bytes(row.recordHash));
    auth = hash(auth, be(h, 8), Buffer.of(row.auth.length), ...row.auth.map(bytes));
    if (h === end || cuts[i] !== "0") {
      segments.push({ count: parts.length, q, r: expanded });
      frames.push(Buffer.concat([uintLE(0, 2), uintLE(parts.length, 4), u(q), u(q), ...parts]));
      parts = [];
      q = expanded = 0;
    }
  }
  const encoded = stream(frames);
  const Q = segments.reduce((total, s) => total + s.q, 8);
  const R = segments.reduce((total, s) => total + s.r, 8);
  return {
    start,
    end,
    segments,
    L: encoded.length,
    Q,
    R,
    hash: hex(createHash("sha256").update(encoded).digest()),
    replayCommitment: hex(replay),
    authListCommitment: hex(auth),
  };
}
const layouts = Array.from({ length: 81 }, (_, k) => {
  const cuts = k.toString(3).padStart(4, "0");
  const batches = [];
  let start = 1;
  for (let h = 1; h <= 5; h++) {
    if (h === 5 || cuts[h - 1] === "2") {
      batches.push(batch(start, h, cuts));
      start = h + 1;
    }
  }
  return { cuts, batches };
});
for (const [cuts, q, length] of [
  ["0000", 2865, 2887],
  ["0010", 3049, 3093],
  ["1111", 3537, 3647],
]) {
  const [{ L, Q, R }] = layouts[parseInt(cuts, 3)].batches;
  assert.deepEqual([Q, R, L], [q, 1990966, length]);
}
// A separate unsigned codec example. Reuse three real preimages, with
// the expected transition sequence specified independently of the rows.
const kinds = [2, 3, 1, 1, 1, 1];
const plans = [1, 1, 1, 1, 2, 2];
const retryRows = unsignedRows(kinds, {
  firstHeight: 101,
  plans: plans.map((i) => bytes(anchors[i].root)),
});
const retries = kinds.map((kind, i) => ({
  height: 101 + i,
  kind,
  parent: [0, 0, 0, 1, 1, 2][i],
  plan: plans[i],
  published: [0, 0, 1, 1, 2, 2][i],
  anchorBytes: [252, 252, 252, 0, 252, 0][i],
  ssz: hex(retryRows[i].record),
}));
const retryStreams = [retries.slice(0, 2), retries.slice(2, 5), retries.slice(5)].map((part) => {
  const inputs = part.map((row) => (row.anchorBytes ? bytes(anchors[row.plan].ssz) : null));
  return hex(
    stream([
      none(
        part.map((row) => bytes(row.ssz)),
        inputs,
      ),
    ]),
  );
});
// Reframe each malformed payload with correct outer lengths. This tests
// preflight independently of errors in framing, compression or Blob packing.
function invalidEntry(name, height, input, extraLength = 0) {
  const c = compact(rows[height - 1]);
  const body = Buffer.concat([uintLE(c.length + extraLength, 4), c, input]);
  const frame = Buffer.concat([uintLE(0, 2), uintLE(1, 4), u(body.length), u(body.length), body]);
  return { name, parent: records[height - 1].parent, stream: hex(stream([frame])) };
}
const update = bytes(anchors[2].ssz);
const invalid = [
  invalidEntry("missing retry preimage", 2, Buffer.alloc(0)),
  invalidEntry("truncated retry preimage", 2, update.subarray(1)),
  invalidEntry("anchor inside compact length", 2, update, 252),
  invalidEntry("extra UPDATE byte", 2, Buffer.concat([update, Buffer.of(0)])),
  invalidEntry("preimage on INHERIT", 5, update),
];
emit({ anchors, records, layouts, retries, retryStreams, invalid });
