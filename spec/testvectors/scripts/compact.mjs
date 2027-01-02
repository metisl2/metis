// Independent projection of canonical SSZ fields by byte offset.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { gunzipSync } from "node:zlib";
import { emit, keccak, pair, uintLE } from "./reference.mjs";

const raw = (s) => Buffer.from(s.slice(2), "hex");
const hex = (b) => "0x" + b.toString("hex");
const hash = (...b) => Buffer.from(keccak(Buffer.concat(b)), "hex");
const u = (n) => uintLE(n, 8);
const le = (n) => uintLE(n, 4);
const field = (n) => Buffer.alloc(32, n);
function domain(label) {
  const d = field(0);
  d.write(label);
  return d;
}
export function tree(fields) {
  let row = Array.from({ length: 2 ** Math.ceil(Math.log2(fields.length)) }, (_, i) => {
    const chunk = field(0);
    fields[i]?.copy(chunk);
    return chunk;
  });
  while (row.length > 1) {
    row = row.filter((_, i) => i % 2 === 0).map((a, i) => pair(a, row[2 * i + 1]));
  }
  return row[0];
}
export function compact(record, previous) {
  const part = (a, b) => record.subarray(a, b);
  const tag = record[32] | (record[497] << 2);
  const offset = record.readUInt32LE(189);
  assert.equal(record.readUInt32LE(185), 193);
  assert.equal(record.readUInt32LE(485), 304);
  assert.equal(offset, tag === 5 ? 530 : record[806] === 3 ? 814 : 812);
  const fields = [Buffer.of(tag)];
  if (!previous)
    fields.push(part(0, 32), part(33, 41), part(57, 89), part(269, 285), part(317, 381));
  if (!previous || previous[32] === 1) fields.push(part(381, 413));
  fields.push(part(193, 225), part(421, 437), part(445, 485), part(489, 497), part(89, 121));
  if (tag === 5) fields.push(part(121, 153), part(41, 49));
  else {
    fields.push(part(498, 506), part(594, 610), part(530, 562), part(642, 674));
    if (tag === 2) fields.push(part(678, 718));
    fields.push(part(782, 790), part(798, 806), part(41, 49));
    if (tag === 3) fields.push(part(806, 807), part(812, offset));
  }
  return Buffer.concat([...fields, record.subarray(offset)]);
}
export function none(records, anchors = []) {
  const body = Buffer.concat(
    records.flatMap((r, i) => {
      const bytes = compact(r, records[i - 1]);
      return [le(bytes.length), bytes, anchors[i] ?? Buffer.alloc(0)];
    }),
  );
  return Buffer.concat([uintLE(0, 2), le(records.length), u(body.length), u(body.length), body]);
}
export function stream(segments, dictionary = le(0)) {
  const body = Buffer.concat(segments);
  return Buffer.concat([le(body.length), body, dictionary]);
}

// Generate a contiguous unsigned history including all predecessor choices.
// This tests DA reconstruction only. No signing keys or execution state are assumed.
export function unsignedRows(branches, { firstHeight = 1, plans, large, opening } = {}) {
  const network = field(0x91);
  let parent = [u(firstHeight - 1), u(41), u(255), field(2), field(3), field(4), field(5)];
  const chain = [];
  for (const branch of branches) {
    const h = chain.length + firstHeight;
    const kind = branch === 5 ? 1 : Math.min(branch, 3);
    const pred =
      kind !== 3
        ? 0
        : branch === 3
          ? 1
          : branch === 4
            ? 4
            : branch === 7
              ? 2
              : branch === 8
                ? 5
                : 3;
    const stage = branch === 6 ? 7 : branch - 8;
    const t = parent[2].readBigUInt64LE();
    const open = u(t);
    const exec = u(t + BigInt(h % 2));
    const signed = t + 2n + BigInt(h % 2);
    const start = signed + (h === 3 ? 86400n : h % 2 ? 4n : 0n);
    const result = u(start + (kind === 2 ? 2n : 0n));
    const ctx = [
      field(h),
      network,
      le(1),
      Buffer.concat(parent),
      u(h),
      open,
      exec,
      u(1),
      plans ? plans[chain.length] : field(77),
      u(1 << 20),
    ];
    const ctxRoot = tree(ctx.map((x, i) => (i === 3 ? tree(parent) : x)));
    const candidate = Buffer.concat([
      le(8),
      le(8),
      ...(opening ? [u(h), ...opening, field(h)] : []),
      ...(pred === 3 ? [Buffer.alloc(74 * 16, 1)] : []),
    ]);
    const input =
      kind === 2
        ? Buffer.alloc(0)
        : pred === 1
          ? large && h === 5
            ? Buffer.alloc(135000, 0xff)
            : Buffer.of(0xff, 1, 0x80)
          : candidate;
    const descriptor = [
      uintLE(1, 2),
      uintLE(1, 2),
      u(kind === 2 ? 256 : input.length),
      kind === 2 ? field(67) : hash(domain("METIS_OBJECT"), input),
    ];
    const payload = (id) => hash(domain("METIS_PAYLOAD_INPUT"), id, ...descriptor, u(0));
    const execution = field(h + 35);
    let production, root;
    if (branch === 5) {
      production = Buffer.concat([Buffer.of(1), payload(ctxRoot)]);
      root = pair(payload(ctxRoot), uintLE(1, 32));
    } else {
      const attempt = u(h === 2 ? 0xfedcba9876543210n : h);
      const times = [attempt, u(t + 2n), u(t + 3n), u(2)];
      const build = hash(
        domain("METIS_BUILD_CONTEXT"),
        ...ctx.slice(0, 5),
        attempt,
        open,
        exec,
        ...times.slice(1),
        ...ctx.slice(7),
      );
      const id = hash(domain("METIS_AUCTION_ID"), network, u(h), parent[3], attempt, build);
      const bid = [
        field(102),
        id,
        u(h === 1 ? 0 : 256),
        u(h === 2 ? 0xffffffffffffffffn : 0),
        payload(id),
        execution,
      ];
      const selection = [id, hash(domain("METIS_BID_ID"), tree(bid)), u(signed), u(signed + 2n)];
      const decision = [u(start), Buffer.of(pred)];
      const locator = pred === 3 ? [Buffer.of(15), Buffer.of(stage)] : [];
      const evidence = pair(
        locator.length ? tree(locator) : field(0),
        uintLE(Number(pred === 3), 32),
      );
      root = pair(
        tree([...times, tree(bid), tree(descriptor), tree(selection), ...decision, evidence]),
        field(0),
      );
      production = Buffer.concat([
        Buffer.of(0),
        ...times,
        ...bid,
        ...descriptor,
        ...selection,
        ...decision,
        le(313),
        Buffer.of(Number(pred === 3)),
        ...locator,
      ]);
    }
    const price = u(h === 1 ? 0 : h === 2 ? 0xffffffffffffffffn : 0x0102030405060708n);
    const body = Buffer.concat([...ctx, le(304), price, production]);
    const header = [
      network,
      Buffer.of(kind),
      u(h),
      result,
      exec,
      parent[3],
      field(h + 10),
      kind === 1 ? execution : parent[5],
      tree([ctxRoot, root, price]),
    ];
    const block = hash(tree(header), domain("METIS_BLOCK_ID"));
    const record = Buffer.concat([...header, le(193), le(193 + body.length), body, input]);
    const first = compact(record);
    const next = compact(record, chain.at(-1)?.record);
    chain.push({ record, first, next, block, tail: input.length });
    parent = [
      u(h),
      u(parent[1].readBigUInt64LE() + BigInt(kind === 1)),
      result,
      block,
      header[6],
      header[7],
      kind === 1 ? field(h + 90) : parent[6],
    ];
  }
  return chain;
}

function matrix(large = false) {
  const branches = [1, 1, 2, 1, 3, 2, 2, 5, 3, 3, 5, 5, 6, 6, 1, 4, 7, 8, 9, 10, 11, 12, 13, 14];
  const chain = unsignedRows(branches, { large });
  if (large) {
    const digest = hash(...chain.slice(0, 5).flatMap(({ record }) => [le(record.length), record]));
    return { tailLength: 135000, fill: 255, digest: hex(digest) };
  }
  const lengths = new Set(
    chain.flatMap(({ first, next, tail }) => [first.length - tail, next.length - tail]),
  );
  assert.deepEqual(
    lengths,
    new Set([425, 273, 241, 465, 313, 281, 426, 274, 242, 428, 276, 244, 353, 201, 169]),
  );
  return chain.map(({ record, first, next, block, tail }) => ({
    ssz: hex(record),
    first: hex(first.subarray(0, first.length - tail)),
    next: hex(next.subarray(0, next.length - tail)),
    block: hex(block),
  }));
}

// Open the same key at two heights, with different request sequences. The
// physical dictionary has only one entry, even across a Segment boundary.
function repeatedKey() {
  const signed = readFileSync(new URL("../normal.ssz", import.meta.url));
  const keys = signed.subarray(signed.readUInt32LE(8), signed.readUInt32LE(12));
  const first = keys.subarray(keys.readUInt32LE(0), keys.readUInt32LE(4));
  const algorithm = first.subarray(0, 2);
  const key = first.subarray(first.readUInt32LE(2));
  assert.equal(key.length, 1952);
  const id = hash(domain("METIS_KEY_ID"), field(0x91), algorithm, key);
  const records = unsignedRows([1, 1], { opening: [algorithm, id] }).map((row) => row.record);
  const dictionary = Buffer.concat([le(1), algorithm, id, le(key.length), key]);
  return {
    id: hex(id),
    stream: hex(
      stream(
        records.map((r) => none([r])),
        dictionary,
      ),
    ),
    ssz: records.map(hex),
  };
}

// RFC 8878: one last raw block, no frame content size, 1 KiB window.
// A valid frame may be longer than the uncompressed Segment.
function frames(plain) {
  const n = plain.length;
  const wrap = (frame, q = n, count = 2, codec = 1) =>
    hex(stream([Buffer.concat([uintLE(codec, 2), le(count), u(q), u(frame.length), frame])]));
  const rawFrame = (descriptor = 0, window = 0, id = []) =>
    Buffer.concat([
      Buffer.from([0x28, 0xb5, 0x2f, 0xfd, descriptor, window, ...id]),
      le(n * 8 + 1).subarray(0, 3),
      plain,
    ]);
  const frame = rawFrame();
  // A second valid frame producing no bytes isolates the one-frame rule from Q.
  const empty = Buffer.from("28b52ffd2000010000", "hex");
  return {
    valid: wrap(frame),
    invalid: {
      truncated: wrap(frame.subarray(0, -1)),
      concatenated: wrap(Buffer.concat([frame, empty])),
      doubled: wrap(Buffer.concat([frame, frame])),
      trailing: wrap(Buffer.concat([frame, Buffer.of(0)])),
      count: wrap(frame, n, 1),
      zeroID: wrap(rawFrame(1, 0, [0])),
      dictionary: wrap(rawFrame(1, 0, [7])),
      reserved: wrap(rawFrame(8)),
      window: wrap(rawFrame(0, 0x78)),
      checksum: wrap(Buffer.concat([rawFrame(4), le(0)])),
      excessOutput: wrap(frame, n - 1),
      none: wrap(plain, n - 1, 2, 0),
      skippable: wrap(Buffer.concat([Buffer.from("502a4d1800000000", "hex"), frame])),
    },
  };
}

// These signed Auction fixtures have one winning Bid and one Result per
// height, without KeyReveal statements. Project their canonical SSZ once,
// independently of the compact carrier, Anchor preimages and Segment cuts.
const be = (n, width) => uintLE(n, width).reverse();
const tagHash = (name) => hash(Buffer.from(name));

export function projectAuction(record, height) {
  assert.equal(record.readBigUInt64LE(33), BigInt(height));
  assert.equal(record[497], 0);
  const part = (a, b) => record.subarray(a, b);
  const fields = (...offsets) => offsets.slice(1).map((end, j) => part(offsets[j], end));
  const network = part(0, 32);
  const parent = part(57, 89);
  const header = tree(fields(0, 32, 33, 41, 49, 57, 89, 121, 153, 185));
  const block = hash(header, domain("METIS_BLOCK_ID"));
  const bid = tree(fields(530, 562, 594, 602, 610, 642, 674));
  const base = [network, u(height), parent, part(317, 349), part(498, 506)];
  const winner = tree([
    ...base,
    Buffer.of(2),
    part(594, 602),
    part(530, 562),
    hash(domain("METIS_BID_ID"), bid),
    hash(bid, domain("METIS_BID_SIGN")),
  ]);
  const result = tree([
    ...base,
    Buffer.of(4),
    u(0),
    part(193, 225),
    block,
    hash(header, domain("METIS_BLOCK_SIGN")),
  ]);
  const recordHash = hash(
    tagHash("METIS_REPLAY_RECORD_V1"),
    be(height, 8),
    be(record.length, 4),
    record,
  );
  return { height, network, parent, recordHash, block, auth: [winner, result] };
}

export function commitments(records) {
  const { network, height, parent } = records[0];
  const bounds = [be(height, 8), be(records.at(-1).height, 8), parent];
  let auth = hash(tagHash("METIS_AUTH_LIST"), network, be(1, 4), ...bounds);
  let replay = hash(tagHash("METIS_REPLAY_INIT_V1"), network, ...bounds);
  for (const row of records) {
    auth = hash(auth, be(row.height, 8), Buffer.of(row.auth.length), ...row.auth);
    replay = hash(tagHash("METIS_REPLAY_STEP_V1"), replay, row.recordHash);
  }
  return { replayCommitment: hex(replay), authListCommitment: hex(auth) };
}

if (import.meta.main) {
  const archive = new URL("../consensus-history.tar.gz", import.meta.url);
  const records = [1, 2].map((h) => {
    const r = execFileSync("tar", ["-xOzf", fileURLToPath(archive), `${h}.ssz`]);
    return r.subarray(16, r.readUInt32LE(4));
  });
  const same = stream([none(records)]);
  const split = stream(records.map((r) => none([r])));
  assert.deepEqual([same.length, split.length], [784, 958]);
  const { Rows, Batches, Prefixes, Upgrades } = JSON.parse(
    gunzipSync(
      readFileSync(new URL("../execution-parameters/scheduled-backlog.json.gz", import.meta.url)),
    ),
  );
  const scheduled = Batches.map((m, i) => {
    const group = Rows.slice(m.startHeight - 1, m.endHeight).map((row) => raw(row.Replay));
    return {
      version: i + 1,
      prefix: Prefixes[i],
      upgrades: Upgrades.slice(0, i),
      stream: hex(stream([none(group)])),
      lengths: group.map((r, j) => compact(r, group[j - 1]).length),
    };
  });
  assert.deepEqual(
    scheduled.flatMap((x) => x.lengths),
    [3205, 465, 465, 636, 281],
  );
  const rows = matrix();
  const noRevealStart = raw(rows[2].first).readBigUInt64LE(449);
  const maxTime = (1n << 64n) - 1n;
  emit({
    ...commitments(records.map((r, i) => projectAuction(r, i + 1))),
    same: hex(same),
    split: hex(split),
    ssz: records.map(hex),
    matrix: rows,
    // Recommit normal.ssz with each declaration for the standalone replay folds.
    candidateLimits: [
      { limit: 1048575, valid: false },
      { limit: 1048576, valid: true },
      { limit: 8388608, valid: true },
      { limit: 8388609, valid: false },
    ],
    // Consecutive predicate-1 deliveries. Reconstruct the second tail by
    // repetition so the boundary vectors do not store megabytes of padding.
    candidateTails: {
      first: 8,
      second: 9,
      fill: 255,
      cases: [
        { limit: 1048576, length: 1048576, callbacks: 2 },
        { limit: 1048576, length: 1048577, callbacks: 0 },
        { limit: 1048575, length: 1, callbacks: 0 },
        { limit: 8388609, length: 1, callbacks: 0 },
      ],
    },
    repeatedKey: repeatedKey(),
    large: matrix(true),
    scheduled,
    frames: frames(same.subarray(26, -4)),
    invalid: [
      [0, 0, "81", "tag"],
      [0, 33, hex(u(0)), "height"],
      // Advance only Parent.Time past Open, leaving execution and selection valid.
      [0, 81, hex(u(256)), "open"],
      [0, 225, hex(u(257)), "execution"],
      [0, 313, hex(u(0)), "attempt"],
      [0, 401, hex(u(256)), "early-selection"],
      // Decision starts at signing, so only the selection deadline fails.
      [0, 401, hex(Buffer.concat([u(259), u(259)])), "late-selection"],
      [0, 417, hex(u(261)), "early-result"],
      [0, 265, hex(u(1048575)), "candidate-limit"],
      [0, 265, hex(u(8388609)), "candidate-limit"],
      ...[1, 2, 3].map((n) => [0, 409, hex(u(258 + n)), "recovery"]),
      // Result equals Start. Only the checked addition of the window overflows.
      [0, 409, hex(Buffer.concat([u(maxTime), u(maxTime)])), "overflow"],
      [2, 401, hex(u(0)), "length"],
      [2, 401, hex(u(1048577)), "length"],
      [2, 457, hex(u(noRevealStart + 1n)), "no-reveal"],
      [4, 425, "00", "predicate"],
      [4, 425, "06", "predicate"],
      [12, 426, "10", "index"],
      [12, 427, "00", "stage"],
      [12, 427, "08", "stage"],
    ].map(([index, offset, bytes, reason]) => ({
      index,
      offset,
      bytes: bytes.startsWith("0x") ? bytes : "0x" + bytes,
      reason,
    })),
    failures: [
      ["same", 1647, 0, "R"],
      ["split", 1647, 1, "R"],
      ["same", 761, 0, "Q"],
      ["same", 762, 0, "R"],
      ["split", 913, 1, "Q"],
    ],
  });
}
