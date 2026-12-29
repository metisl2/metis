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
function tree(fields) {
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
// Project a native unsigned record without using either client codec.
export function publicRecord(f) {
  if (f[32] !== 3) return f;
  const offset = f.readUInt32LE(189);
  const candidate = f.subarray(offset);
  assert.equal(f.readBigUInt64LE(670), BigInt(candidate.length));
  assert.deepEqual(f.subarray(678, 710), hash(domain("METIS_OBJECT"), candidate));
  const p = f[798];
  let tail = Buffer.alloc(0);
  if (p !== 1 && p !== 4) {
    tail = candidate.subarray(candidate.readUInt32LE(4));
    assert.equal(tail.length % 74, 0);
    if (p === 3) tail = tail.subarray(0, 74 * (f[804] + Number(f[805] >= 6)));
  }
  return Buffer.concat([f.subarray(0, offset), tail]);
}
export function compact(record, previous) {
  const part = (a, b) => record.subarray(a, b);
  const tag = record[32] | (record[489] << 2);
  const offset = record.readUInt32LE(189);
  assert.equal(record.readUInt32LE(185), 193);
  assert.equal(record.readUInt32LE(485), 296);
  assert.equal(offset, tag === 5 ? 522 : record[798] === 3 ? 806 : 804);
  const fields = [Buffer.of(tag)];
  if (!previous)
    fields.push(part(0, 32), part(33, 41), part(57, 89), part(269, 285), part(317, 381));
  if (!previous || previous[32] === 1) fields.push(part(381, 413));
  fields.push(part(193, 225), part(421, 437), part(445, 485), part(89, 121));
  if (tag === 5) fields.push(part(121, 153), part(41, 49));
  else {
    fields.push(part(490, 498), part(586, 602), part(522, 554), part(634, 666));
    if (tag === 2 || tag === 3) fields.push(part(670, 710));
    fields.push(part(774, 782), part(790, 798), part(41, 49));
    if (tag === 3) fields.push(part(798, 799), part(804, offset));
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
      branch === 15
        ? 6
        : kind !== 3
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
    const count = pred === 4 ? 1025 : pred === 6 ? 1 : 0;
    const candidate = Buffer.concat([
      le(8),
      le(8 + 4 * count),
      ...Array.from({ length: count }, () => le(4 * count)),
      ...(opening ? [u(h), ...opening, field(h)] : []),
      ...(pred === 3 ? [Buffer.alloc(74 * 16, 1)] : []),
    ]);
    const input =
      kind === 2
        ? Buffer.alloc(0)
        : large && h === 5
          ? Buffer.concat([le(8), le(135012), le(4), Buffer.alloc(135000, 0xff)])
          : pred === 1
            ? Buffer.of(0xff, 1, 0x80)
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
    const body = Buffer.concat([...ctx, le(296), production]);
    const header = [
      network,
      Buffer.of(kind),
      u(h),
      result,
      exec,
      parent[3],
      field(h + 10),
      kind === 1 ? execution : parent[5],
      pair(ctxRoot, root),
    ];
    const block = hash(tree(header), domain("METIS_BLOCK_ID"));
    const record = publicRecord(
      Buffer.concat([...header, le(193), le(193 + body.length), body, input]),
    );
    const first = compact(record);
    const next = compact(record, chain.at(-1)?.record);
    chain.push({ record, first, next, block, tail: record.length - record.readUInt32LE(189) });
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
  const branches = [
    1, 1, 2, 1, 3, 2, 2, 5, 3, 3, 5, 5, 6, 6, 1, 4, 7, 8, 9, 10, 11, 12, 13, 14, 15,
  ];
  if (large) branches[4] = 1;
  const chain = unsignedRows(branches, { large });
  if (large) {
    const digest = hash(...chain.slice(0, 5).flatMap(({ record }) => [le(record.length), record]));
    return {
      prefix: hex(chain[4].next.subarray(0, -135000)),
      tailLength: 135000,
      fill: 255,
      digest: hex(digest),
    };
  }
  const lengths = new Set(
    chain.flatMap(({ first, next, tail }) => [first.length - tail, next.length - tail]),
  );
  assert.deepEqual(
    lengths,
    new Set([417, 265, 233, 457, 305, 273, 458, 306, 274, 460, 308, 276, 345, 193, 161]),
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

if (import.meta.main) {
  const archive = new URL("../consensus-history.tar.gz", import.meta.url);
  const records = [1, 2].map((h) => {
    const r = execFileSync("tar", ["-xOzf", fileURLToPath(archive), `${h}.ssz`]);
    return r.subarray(16, r.readUInt32LE(4));
  });
  const same = stream([none(records)]);
  const split = stream(records.map((r) => none([r])));
  assert.deepEqual([same.length, split.length], [768, 942]);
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
    [3197, 457, 457, 628, 273],
  );
  // Minimum sizes cover only the enclosing offsets and mandatory slots.
  // Authentication of the original bytes is tested by the State histories.
  const invalidExtents = [];
  const extent = (predicate, tail, minimum, index = 0, stage = 0, limit = 1024) =>
    invalidExtents.push({ predicate, tail, minimum, index, stage, limit });
  extent(1, 0, 1);
  for (const limit of [1024, 2048, 65535]) extent(4, 0, 8 + 4 * (limit + 1), 0, 0, limit);
  for (const stage of [1, 2, 3, 4, 5, 6, 7]) {
    for (const index of [0, 15])
      extent(3, 74 * (index + Number(stage >= 6)), 8 + 74 * (index + 1), index, stage);
  }
  for (const count of [0, 1, 16]) {
    for (const id of [2, 5, 6]) extent(id, count * 74, (id === 6 ? 12 : 8) + count * 74);
  }
  const rows = matrix();
  const noRevealStart = raw(rows[2].first).readBigUInt64LE(441);
  const maxTime = (1n << 64n) - 1n;
  emit({
    same: hex(same),
    split: hex(split),
    ssz: records.map(hex),
    matrix: rows,
    invalidExtents,
    // Consecutive predicate-1 deliveries. Test the declared original extent without appending private bytes.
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
      [0, 305, hex(u(0)), "attempt"],
      [0, 393, hex(u(256)), "early-selection"],
      // Decision starts at signing, so only the selection deadline fails.
      [0, 393, hex(Buffer.concat([u(259), u(259)])), "late-selection"],
      [0, 409, hex(u(261)), "early-result"],
      [0, 265, hex(u(1048575)), "candidate-limit"],
      [0, 265, hex(u(8388609)), "candidate-limit"],
      ...[1, 2, 3].map((n) => [0, 401, hex(u(258 + n)), "recovery"]),
      // Result equals Start. Only the checked addition of the window overflows.
      [0, 401, hex(Buffer.concat([u(maxTime), u(maxTime)])), "overflow"],
      [2, 393, hex(u(0)), "length"],
      [2, 393, hex(u(1048577)), "length"],
      [2, 449, hex(u(noRevealStart + 1n)), "no-reveal"],
      [4, 457, "00", "predicate"],
      [4, 457, "07", "predicate"],
      [12, 458, "10", "index"],
      [12, 459, "00", "stage"],
      [12, 459, "08", "stage"],
    ].map(([index, offset, bytes, reason]) => ({
      index,
      offset,
      bytes: bytes.startsWith("0x") ? bytes : "0x" + bytes,
      reason,
    })),
    failures: [
      ["same", 1631, 0, "R"],
      ["split", 1631, 1, "R"],
      ["same", 745, 0, "Q"],
      ["same", 746, 0, "R"],
      ["split", 897, 1, "Q"],
    ],
  });
}
