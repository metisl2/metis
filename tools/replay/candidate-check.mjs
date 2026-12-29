// The case list is independent of the observed traces. In particular a missing
// branch cannot silently turn into a successful zero-cost measurement.
import assert from "node:assert/strict";
import {
  checkAccess,
  checkExecution,
  checkCutoff,
  checkSlotControl,
  checkOrigin,
  checkSlots,
  checkRejections,
  checkCopies,
} from "./candidate-evidence.mjs";
import { readFileSync, readdirSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const [phase, group, dir, control, base] = process.argv.slice(2);
const cases = {
  wp1: "normal malformed tail wire metadata",
  "wp2-view": "view",
  wp2: "row",
  "wp3-exec":
    "stored conditional 4096 4097 first last nonce64 encoding64 malformed count-before-reveal reveal-before-tx",
  "wp3-import":
    "signed bundle published origin queue wal alternate wal-restart cold request signature receipt-error penalty overlap-witness overlap-local overlap-height overlap-source overlap-expected overlap-opening",
  "wp3-recovery":
    "delivery direct prepared fields bid raise expired resume cold-resume wal-resume wal-cold-resume wal-only unsigned reserved",
  "wp3-draft": "trim retry fallback",
  boundaries:
    "direct-full direct-ack direct-late direct-early direct-promote submit pool signed-archive bid-signature bid-opening overlap-bad-witness witness-row selected-request selected-signature selected-opening selected-sidecar pending-conflict pending-alternate cutoff-closed-late cutoff-unreliable-late cutoff-inclusive cutoff-wrong-descriptor",
};
const names = cases[group].split(" ").sort();
const paired = phase !== "baseline" && group !== "boundaries";
const save = (name, rows) =>
  writeFileSync(join(dir, name + ".jsonl"), rows.map((row) => JSON.stringify(row) + "\n").join(""));
const load = (path) =>
  readFileSync(path, "utf8")
    .trim()
    .split("\n")
    .map((row) => JSON.parse(row));
function split(events) {
  const result = new Map();
  let active;
  for (const e of events) {
    if (e.event === "begin") {
      assert(!active && !result.has(e.id), e.id);
      active = e.id;
      result.set(active, []);
    }
    assert.equal(active, e.id);
    result.get(active).push(e);
    if (e.event === "end") active = null;
  }
  assert(!active);
  return result;
}
const count = (events, event) => events.filter((e) => e.event === event).length;
function budget(events, name, limit) {
  assert.equal(count(events, name), limit, events[0].id + " " + name);
}
const controls = split(load(control));
// Every case has a budget for all four operations, including zero. Exercise
// the same gate with one additional real invocation from the control run.
const controlled = ["record", "delivery", "geth", "scan"];
const checks = [],
  budgets = [],
  copies = [];
function checkLoads(events, limits) {
  for (const name of controlled) budget(events, name, limits[name]);
}
function calibrate(events, limits) {
  checkLoads(events, limits);
  for (const name of controlled) {
    const id = events[0].id;
    const extra = controls
      .get("control-" + name)
      .slice(1, -1)
      .map((e) => ({ ...e, id }));
    assert.equal(count(extra, name), 1);
    assert.equal(count(controls.get("control-none"), name), 0);
    const expected = limits[name];
    const injected = split([...events.slice(0, -1), ...extra, events.at(-1)]).get(id);
    assert.throws(
      () => checkLoads(injected, limits),
      (e) =>
        e instanceof assert.AssertionError && e.actual === expected + 1 && e.expected === expected,
    );
    checks.push({ id, name, expected, actual: count(injected, name), rejected: true });
  }
}
checkSlotControl(controls.get("control-slots"));

const range = (n) => Array.from({ length: n }, (_, i) => i);
// The sender, recipient and signing journal have independent obligations.
// A retry repeats the inbound verification but does not write a new receipt.
function checkDirect(id, events, frames, receipt) {
  const rows = [];
  for (const [site, delivery, scan] of [
    ["SelectedInput", 1, 1],
    ["recordDirect", frames, frames],
    ["checkDeliveredCandidate", receipt, 0],
    ["", 1 + frames + receipt, 1 + frames],
  ]) {
    const calls = events.filter((e) => e.site.includes(site));
    for (const [op, n] of [
      ["delivery", delivery],
      ["scan", scan],
      ["delivery-witnesses", scan],
    ]) {
      assert.equal(count(calls, op), n, [id, site || "total", op].join(" "));
    }
    rows.push({ id, site: site || "total", delivery, scan });
  }
  return rows;
}

function checkDecodes(id, events, expected, errors = []) {
  const decodes = events.filter((e) => e.event === "geth");
  const results = events.filter((e) => ["geth-ok", "geth-error"].includes(e.event));
  const key = (e) => [
    e.execution,
    e.index,
    e.buffer,
    e.owner,
    e.height,
    e.source,
    e.bytes,
    e.phase,
  ];
  assert.deepEqual(results.map(key), decodes.map(key), id + " decoder outcomes");
  assert.deepEqual(
    decodes.map((e) => [e.execution, e.index]),
    expected.flatMap(([pass, indices]) => indices.map((i) => [pass, i])),
    id + " decode positions",
  );
  assert.deepEqual(
    results.filter((e) => e.event === "geth-error").map((e) => [e.execution, e.index]),
    errors,
    id + " decoder errors",
  );
  const requests = events.filter((e) => e.event === "reader");
  assert.deepEqual(
    decodes.filter((e) => e.owner).map((e) => [e.execution, e.index, e.owner, e.height, e.source]),
    requests.map((e) => [e.execution, e.index, e.buffer, e.height, e.source]),
    id + " reader ownership",
  );
}

const trace = load(join(dir, "events"));
const observed = split(trace);
const previous = paired ? split(load(join(base, "trace", group, "events"))) : null;
assert.deepEqual([...observed.keys()].sort(), names, group + " observed cases");
if (paired) assert.deepEqual([...previous.keys()].sort(), names, group + " reference cases");
const reads = [
  "read-wal",
  "write-wal",
  "history",
  "witness",
  "read-delivery",
  "write-delivery",
  "intent",
  "has-signature",
  "signature",
  "reserve",
  "backend",
  "response",
  "receipt",
  "publish",
  "halt",
  "selection",
];
const physical = [];
const rejections = checkRejections(group, dir);
const copyControls = { map: [59], signature: [37], key: [43], reveal: [53, 47] };
for (const [kind, lengths] of Object.entries(copyControls)) {
  const event = "copy-" + kind;
  assert.deepEqual(
    controls
      .get("control-" + kind)
      .filter((e) => e.event === event)
      .map((e) => e.bytes),
    lengths,
    event + " positive control",
  );
  budget(controls.get("control-none"), event, 0);
}
const guards = [];
for (const pass of ["plain", "observed"])
  assert.deepEqual(readdirSync(join(dir, pass)).sort(), names.map((id) => id + ".json").sort());
const semantics = [],
  manifest = [],
  totals = [];
for (const id of names) {
  const file = id + ".json";
  const data = readFileSync(join(dir, "plain", file));
  assert(data.equals(readFileSync(join(dir, "observed", file))), "instrumentation changed " + id);
  if (paired)
    assert(
      data.equals(readFileSync(join(base, "trace", group, "plain", file))),
      "semantic difference " + id,
    );
  semantics.push({ id, output: "plain/" + file, bytes: data.length });
  const events = observed.get(id);
  const journal = {};
  if (group !== "boundaries") {
    const isolation =
      group === "wp1"
        ? ["normal", "tail", "malformed"].includes(id)
        : group === "wp2-view" ||
          (group === "wp3-exec" && !["stored", "conditional"].includes(id)) ||
          (group === "wp3-recovery" && id === "fields");
    budget(events, "copy", Number(isolation));
    budget(events, "envelope-copy", 0);
    // Repair writes the verified original to a separate database field.
    // Checking an overlap must never materialize that output.
    const repair = group === "wp3-import" && id === "penalty";
    budget(events, "original-output", Number(repair));
    if (repair) {
      const original = events.find((e) => e.event === "record");
      const output = events.find((e) => e.event === "original-output");
      assert(original.buffer && original.bytes > 0);
      assert.equal(output.buffer, original.buffer);
      assert.equal(output.bytes, original.bytes);
    }
    assert.deepEqual(
      events.filter((e) => e.event === "public-prefix" && e.bytes).map((e) => e.bytes),
      group === "wp1" && id === "tail" ? [74] : [],
      id + " public commitment bytes",
    );
    const build =
      group === "wp3-draft" ||
      (group === "wp3-recovery" && ["delivery", "direct", "fields"].includes(id));
    budget(events, "encode", Number(build));
    budget(events, "encode-delivery", Number(build && id !== "fallback") + Number(id === "fields"));
    if (group === "wp3-recovery") {
      const fresh = ["delivery", "direct", "fields", "prepared"].includes(id);
      budget(events, "encode-result", Number(fresh));
      const frames = events.filter((e) => e.event === "encode-record" && e.bytes > 0);
      const output = id === "resume" || id === "cold-resume" || id === "reserved";
      assert.equal(frames.length, Number(fresh) + Number(output), id + " nonempty signed carrier");
    }
  }
  const required = {};
  const expect = (name, limit) => {
    required[name] = limit;
  };
  const overlap = id.startsWith("overlap-");
  if (group === "wp1" || group === "wp2" || group === "wp2-view") {
    expect("record", +(id === "metadata"));
    expect("replay", +(id === "wire"));
    expect("scan", +(id !== "metadata" && id !== "row"));
    expect("geth", +(id === "view"));
  } else if (group === "wp3-exec") {
    const total =
      { stored: 4, conditional: 4, 4096: 4096, first: 2, last: 4097, nonce64: 65, encoding64: 66 }[
        id
      ] ?? 0;
    const prefix = { first: 1, last: 4096, nonce64: 65, encoding64: 65 }[id] ?? 0;
    expect("state", +(total > 0));
    expect("reader", total);
    expect("witness-state", +(prefix > 0));
    expect("geth", total);
    expect("scan", +(id !== "stored" && id !== "conditional"));
    for (const e of events.filter((e) => e.event === "witness-state"))
      assert.equal(e.index, prefix);
    for (const pass of [1, 2]) {
      const positions = events
        .filter((e) => e.event === "position" && e.execution === pass)
        .map((e) => e.index);
      const expected = pass === 1 ? prefix || total : prefix;
      assert.deepEqual(
        positions,
        Array.from({ length: expected }, (_, i) => i),
        id + " prefix",
      );
    }
  } else if (group === "wp3-import") {
    if (overlap) {
      const read = ["overlap-witness", "overlap-local", "overlap-source"].includes(id);
      expect("history", +read);
      expect("witness", +read);
      expect("record", 1);
      expect(
        "scan",
        {
          "overlap-witness": 4,
          "overlap-local": 4,
          "overlap-height": 0,
          "overlap-expected": 1,
          "overlap-source": 3,
          "overlap-opening": 0,
        }[id],
      );
      expect("geth", +read);
      expect("state", +read);
      expect("publish", 0);
    } else if (id === "penalty") {
      expect("scan", 4);
      expect("record", 1);
      expect("geth", 1);
      expect("state", 1);
    } else {
      expect("read-wal", +!["request", "cold"].includes(id));
      expect("receipt", +["signed", "alternate", "wal", "receipt-error"].includes(id));
      expect("publish", +!["request", "signature", "receipt-error", "cold"].includes(id));
      const n = { bundle: 2, origin: 2, queue: 3, signature: 0, request: 0 }[id] ?? 1;
      expect("geth", 4 * n);
      expect("record", id === "alternate" ? 2 : id === "cold" ? 0 : 1);
      expect("scan", id === "alternate" ? 2 : id === "request" || id === "signature" ? 0 : 1);
      expect("state", n - Number(id === "queue"));
      expect("queue-state", Number(id === "queue"));
    }
  } else if (group === "wp3-recovery") {
    if (id.includes("resume") || ["reserved", "wal-only", "unsigned"].includes(id)) {
      expect(
        "sealed",
        id === "wal-only" || id === "unsigned"
          ? 0
          : 2 + Number(id.startsWith("wal-")) + Number(id.includes("cold")),
      );
      expect("geth", id === "wal-only" || id === "unsigned" ? 0 : 4);
      expect("state", id === "wal-only" || id === "unsigned" ? 0 : 1);
      expect("backend", Number(id === "reserved"));
      expect("record", Number(id.startsWith("wal-")) + required.sealed);
      expect("read-wal", +(id !== "unsigned"));
      expect(
        "delivery",
        id === "unsigned" || id === "wal-only" ? 0 : 1 + Number(id.startsWith("wal-")),
      );
      expect("scan", required.record);
    } else if (["raise", "bid", "expired"].includes(id)) {
      expect("geth", id === "bid" ? 0 : 4);
      expect("state", Number(id !== "bid"));
      expect("delivery", 1);
      expect("backend", Number(id === "raise"));
      expect("scan", 1);
      expect("encode", 0);
    } else {
      expect("geth", id === "direct" ? 0 : id === "prepared" ? 4 : 8);
      expect("record", 0);
      expect("read-delivery", 2);
      expect("write-delivery", 1);
      expect("state", id === "prepared" ? 1 : 2);
      expect("scan", 1);
      expect("delivery", id === "fields" ? 1 : 2);
    }
  } else if (id.startsWith("selected-")) {
    const selected = id !== "selected-request";
    expect("record", 1 + Number(selected));
    expect("read-wal", Number(selected));
    expect("descriptor", 2 * Number(selected));
    expect("scan", selected ? (id === "selected-opening" ? 1 : 2) : 0);
    expect("reader", 0);
    expect("copy", 0);
    expect("encode-result", 0);
  } else if (id.startsWith("pending-")) {
    const same = Number(id === "pending-alternate");
    expect("record", 1 + 3 * same);
    expect("scan", required.record);
    expect("descriptor", 1 + 5 * same);
    expect("read-wal", 1);
    expect("delivery", 2 * same);
    expect("sealed", 3 * same);
    expect("reader", 4 * same);
    expect("geth", 4 * same);
    expect("state", same);
    expect("selection", 2 * same);
    expect("halt", 1 - same);
    expect("copy", 0);
    expect("encode-result", 0);
  } else if (id.startsWith("cutoff-")) {
    checkCutoff(id, events);
    const accepted = Number(id === "cutoff-inclusive");
    const complete = accepted + Number(id === "cutoff-closed-late");
    const keep = accepted + Number(id === "cutoff-unreliable-late");
    expect("scan", keep);
    expect("copy", keep);
    expect("delivery-witnesses", keep);
    expect("encode-delivery", 2 + keep);
    expect("encode-result", complete);
    expect("encode", 2);
    expect("delivery", 1 + accepted);
    expect("descriptor", 2 + Number(id !== "cutoff-closed-late") + accepted);
    expect("geth", 0);
    expect("reader", 0);
    expect("state", 2 + accepted);
    expect("read-wal", 1);
    expect("selection", 1 + complete);
    expect("read-delivery", 1 + complete);
    expect("write-delivery", complete);
  } else if (
    group === "boundaries" &&
    ["bid-opening", "bid-signature", "witness-row", "overlap-bad-witness"].includes(id)
  ) {
    const badWitness = id === "overlap-bad-witness";
    expect("record", Number(id !== "witness-row"));
    expect("read-wal", Number(id.startsWith("bid-")));
    expect("history", +badWitness);
    expect("witness", +badWitness);
    expect("scan", badWitness ? 4 : 0);
    expect("replay", badWitness ? 8 : 0);
    expect("geth", +badWitness);
    expect("reader", +badWitness);
    expect("state", +badWitness);
    expect("copy", 0);
  } else if (group === "boundaries") {
    const archive = id === "signed-archive";
    const pool = id === "pool";
    const submit = id === "submit";
    const late = id === "direct-late";
    const early = id === "direct-early";
    const promote = id === "direct-promote";
    const resumed = early || promote;
    const direct = id === "direct-full" || id === "direct-ack" || late || early;
    const frames = Number(direct) + Number(id === "direct-ack");
    const built = (direct && !early) || submit || pool;
    expect("record", +archive);
    // An archive cross-check reads the installed NORMAL row independently.
    expect("replay", +archive);
    expect("scan", archive ? 2 : submit || promote ? 1 : frames + Number(direct));
    if (archive) {
      const record = events.find((e) => e.event === "record");
      const stored = events.find((e) => e.event === "replay");
      assert.notEqual(record.buffer, stored.buffer);
      assert.deepEqual(
        events.filter((e) => e.event === "scan").map((e) => e.buffer),
        [stored.buffer, record.buffer],
      );
      for (const e of events.filter((e) => e.event === "geth"))
        assert.equal(e.owner, record.buffer);
    }
    if (direct) checkDirect(id, events, frames, Number(!late));
    expect(
      "delivery",
      frames + Number(direct) + Number(submit || promote) + Number(!late && !pool && !archive),
    );
    expect("state", 1 + Number(submit || (direct && !late && !early)));
    expect("geth", required.state * 4);
    expect("reader", late || pool ? 0 : 4);
    expect("encode", +built);
    expect("encode-delivery", +built);
    expect("encode-result", Number(!late && !pool && !archive));
    expect("write-prepared", Number(late || early));
    expect("write-delivery", required["encode-result"]);
    expect("delivery-witnesses", frames + Number(direct || promote || submit));
    expect("descriptor", archive ? 2 : +built + required.delivery);
    expect("draft-copy", 0);
    expect("copy", 0);
    expect("publish", 0);
    expect("halt", 0);
    expect("read-delivery", archive || pool ? 0 : late ? 1 : 2);
    expect("read-wal", Number(!archive && !pool));
    expect("reserve", archive ? 0 : pool ? 1 : late ? 3 : 4);
    expect("backend", resumed ? 2 : required.reserve);
    expect("response", required.backend);
    expect("has-signature", archive ? 0 : pool ? 2 : resumed ? 10 : late ? 15 : 18);
    expect("signature", archive ? 0 : pool ? 1 : resumed ? 19 : late ? 4 : 7);
    expect("selection", archive || pool ? 0 : resumed ? 8 : late ? 1 : 2);
    // A late frame stops before the receipt authorization and Result
    // reservation. New notices also authenticate the completed selection.
    expect("intent", archive ? 0 : pool ? 1 : resumed ? 27 + Number(early) : late ? 13 : 17);
    if (pool) {
      const entries = events.filter((e) => e.event === "draft-entry").map((e) => e.buffer);
      assert.equal(new Set(entries).size, 4);
      assert.deepEqual(
        events.filter((e) => e.event === "geth").map((e) => e.buffer),
        entries,
      );
    }
  } else {
    expect("scan", Number(id === "fallback"));
    expect("geth", { trim: 6, retry: 8, fallback: 8 }[id]);
    expect("state", { trim: 2, retry: 3, fallback: 6 }[id]);
  }
  if (group === "wp3-draft") {
    const entries = events.filter((e) => e.event === "draft-entry").map((e) => e.buffer);
    assert.equal(entries.length, required.geth, id);
    assert.equal(new Set(entries).size, entries.length);
    // The initial positions are stable identities even when compaction
    // changes the index used by execution on later attempts.
    const indices = (kind) =>
      events.filter((e) => e.event === kind).map((e) => entries.indexOf(e.buffer));
    assert.deepEqual(indices("geth"), Array.from(entries.keys()), id + " decode order");
    const retained = {
      trim: [0, 1, 0, 2, 4, 5],
      retry: [0, 1, 0, 2, 4, 5, 6, 0, 2, 4, 5],
      fallback: [0, 1, 2, 3, 4],
    };
    assert.deepEqual(indices("draft-request"), retained[id], id + " retries");
    const trim = {
      trim: [1, 2, 3, 4, 5],
      retry: [1, 2, 3, 4, 5, 6, 7, 6, 7],
      fallback: [
        0, 1, 2, 3, 4, 5, 6, 7, 1, 2, 3, 4, 5, 6, 7, 2, 3, 4, 5, 6, 7, 3, 4, 5, 6, 7, 4, 5, 6, 7,
      ],
    };
    assert.deepEqual(indices("draft-sender"), trim[id], id + " trim");
    budget(events, "witness-state", required.state - 1);
    budget(events, "draft-copy", entries.length);
  }
  expect("full", 0);
  expect("export", 0);
  manifest.push({ id, group, required });
  const counts = {};
  const seen = new Set();
  for (const event of events.filter((e) => e.event === "scan")) {
    assert(event.buffer && !seen.has(event.buffer), id + " rescanned " + event.buffer);
    seen.add(event.buffer);
  }
  for (const e of events) counts[e.event] = (counts[e.event] ?? 0) + 1;
  assert.equal(counts.geth ?? 0, (counts["geth-ok"] ?? 0) + (counts["geth-error"] ?? 0));
  totals.push({ id, counts });

  // Preserve the historical manifest verbatim. The complete budgets include
  // the formerly implicit zeros and separately counted journal operations.
  const limits = {
    record: 0,
    delivery: 0,
    geth: 0,
    scan: 0,
    sealed: 0,
    replay: 0,
    state: 0,
    "queue-state": 0,
    ...required,
  };
  // The original direct case specified only the validator's budget.
  // Include the in-process sequencer in both totals and calibration.
  if (group === "wp3-recovery" && id === "direct") {
    save("sources", checkDirect(id, events, 1, 1));
    limits.delivery++;
    limits.scan++;
  }
  const fresh = [
    "delivery",
    "direct",
    "prepared",
    "fields",
    "direct-full",
    "direct-ack",
    "direct-early",
    "direct-promote",
    "submit",
    "cutoff-inclusive",
    "cutoff-closed-late",
  ].includes(id);
  const replayedResult = Boolean(required.sealed);
  const installed = id === "pending-alternate" || (id.startsWith("wal-") && replayedResult);
  const sealed = replayedResult
    ? [
        ...(id.includes("cold") ? ["schedule"] : []),
        ...(installed ? ["installed"] : []),
        "sealed",
        "lock",
      ]
    : [];
  const entries = [
    ...(installed ? ["installed"] : []),
    ...(fresh || replayedResult ? ["lock"] : []),
  ];
  const notice = ["prepared", "direct-promote", "direct-early"].includes(id);
  const histories = notice
    ? ["input", ...entries]
    : id === "fallback"
      ? ["lock"]
      : id === "wal-only"
        ? ["installed"]
        : entries;
  const restart = id === "wal-restart";
  const startup = restart || id === "cold";
  const pending = ["wal-only", "pending-conflict"].includes(id) || installed;
  const wal = pending
    ? ["resumeProduction"]
    : restart
      ? ["restorePending", "selectNextRecord"]
      : ["wal", "alternate"].includes(id) ||
          (id.startsWith("selected-") && id !== "selected-request")
        ? ["selectNextRecord"]
        : [];
  const slots = checkSlots(id, events);
  // Gate both a new reference and a historical comparison against the same
  // independent duties. A historical price raise had one extra target probe.
  const selection =
    group === "wp3-recovery" ? (notice ? 8 : fresh || installed ? 2 : Number(replayedResult)) : 0;
  const prior = previous?.get(id);
  for (const name of reads) {
    const expected =
      slots[name] ??
      required[name] ??
      (name === "selection"
        ? selection
        : name === "write-wal"
          ? Number(group === "wp3-import" && required.publish === 1)
          : name === "read-wal"
            ? Number(id === "fallback" || fresh)
            : 0);
    budget(events, name, expected);
    journal[name] = expected;
    const before = paired ? count(prior, name) : undefined;
    if (paired) {
      const legacy =
        ["raise", "expired"].includes(id) &&
        ["intent", "has-signature"].includes(name) &&
        prior.some((e) => e.event === "full");
      assert.equal(before, expected + Number(legacy), id + " reference " + name);
    }
    physical.push({ id, name, before, expected, observed: count(events, name) });
  }
  const extraReads = {
    "wal-has": journal["read-wal"] + Number(startup),
    "wal-get": wal.length,
    "store-signature": journal.response,
    "raw-intent": journal.intent + journal.reserve,
    "has-intent": 0,
    "read-prepared": Number(fresh || id === "direct-late" || id.startsWith("cutoff-")),
    "write-prepared": Number(
      ["direct-late", "direct-early", "cutoff-unreliable-late"].includes(id),
    ),
    "delivery-history": histories.length,
    "history-entry": entries.length,
    ...Object.fromEntries(Object.entries(slots).filter(([name]) => name.startsWith("db-"))),
  };
  for (const [name, expected] of Object.entries(extraReads)) {
    budget(events, name, expected);
    physical.push({ id, name, expected, observed: count(events, name) });
  }
  checkAccess(id, events, sealed, histories, entries, wal);
  for (const [name, expected] of Object.entries({ ...journal, ...extraReads })) {
    const actual = events.find((e) => e.event === name);
    if (!actual) continue;
    assert.throws(() => budget([...events, actual], name, expected), assert.AssertionError);
    guards.push({ id, name, expected, actual: expected + 1, rejected: true });
  }
  if (group === "wp1" || group === "wp3-exec")
    limits.commitments = Number(["tail", "count-before-reveal", "reveal-before-tx"].includes(id));
  if (group === "wp3-recovery") {
    limits["delivery-witnesses"] = Number(fresh) + Number(id === "direct");
    limits.descriptor = {
      delivery: 3,
      direct: 4,
      fields: 3,
      prepared: 2,
      bid: 1,
      raise: 1,
      expired: 1,
      resume: 3,
      "cold-resume": 4,
      "wal-resume": 6,
      "wal-cold-resume": 7,
      "wal-only": 1,
      unsigned: 0,
      reserved: 3,
    }[id];
  }
  if (group === "wp1" || group === "wp2-view") limits.descriptor = Number(id !== "metadata");
  if (group === "wp2") limits.descriptor = 0;
  if (group === "wp3-exec") limits.descriptor = Number(!["stored", "conditional"].includes(id));
  if (overlap || id === "penalty")
    limits.descriptor =
      {
        "overlap-expected": 1,
        "overlap-height": 0,
        "overlap-opening": 1,
        "overlap-source": 3,
      }[id] ?? 4;
  if (group === "boundaries") limits.descriptor ??= Number(id === "bid-opening");
  if (group === "wp3-import" && !overlap && id !== "penalty")
    limits.descriptor = id === "alternate" ? 2 : Number(!["signature", "request"].includes(id));
  if (group === "wp3-draft") limits.descriptor = 1;
  if (group !== "wp3-recovery" && group !== "boundaries")
    limits["encode-result"] = Number(id === "fallback");
  if (group !== "wp3-draft") limits["draft-copy"] = 0;
  limits["envelope-copy"] = 0;
  limits["copy-frame"] = Number(id === "direct-early");
  if (id === "direct-early") {
    const frame = events.find((e) => e.event === "copy-frame");
    for (const name of ["write-prepared", "write-delivery"]) {
      const write = events.find((e) => e.event === name);
      assert(write.bytes > 0 && write.bytes === frame.bytes);
      assert.equal(write.buffer === frame.buffer, name === "write-delivery");
    }
  }
  if (group === "wp3-draft") limits["witness-state"] = limits.state - 1;
  limits["witness-state"] ??= 0;
  if (group === "wp3-import") {
    const prior = id === "penalty" || overlap;
    const accepted = ["penalty", "overlap-witness", "overlap-local"].includes(id);
    const replayed = accepted || id === "overlap-source";
    limits.replay = accepted
      ? 9
      : ({
          "overlap-source": 6,
          "overlap-expected": 1,
          "overlap-opening": 1,
          cold: 1,
        }[id] ?? 0);
    if (prior) {
      const scans = events.filter((e) => e.event === "scan");
      const candidate = events.find((e) => e.event === "record");
      assert.equal(candidate.height, 3);
      assert.equal(candidate.bytes, 1 << 20);
      const opened = accepted || id === "overlap-expected" || id === "overlap-source";
      const incoming = scans.filter((e) => e.buffer === candidate.buffer);
      assert.equal(incoming.length, +opened, id + " input scans");
      for (const e of incoming) {
        assert.equal(e.height, 3, id + " scanned height");
        assert.equal(e.source, "input");
      }
      const history = scans.filter((e) => e.source === "history" && e.height === 1);
      assert.equal(history.length, limits.scan - Number(opened), id + " historical scans");
      for (const e of events.filter((e) => e.event === "geth")) {
        assert.equal(e.height, 1, id + " decoded height");
        assert.equal(e.source, "history");
        assert(history.some((h) => h.buffer === e.owner));
      }
      checkDecodes(id, events, replayed ? [[1, [0]]] : []);
    } else
      checkDecodes(
        id,
        events,
        range(limits.geth / 4).map((i) => [i === 1 && id === "origin" ? 3 : i + 1, range(4)]),
      );
  } else if (group === "wp3-exec") {
    const invalid = ["first", "last", "encoding64"].includes(id);
    const prefix = limits.geth - Number(invalid);
    const main = [[1, range(prefix)]];
    if (invalid) main.push([2, [prefix - 1]]);
    checkDecodes(
      id,
      events,
      main,
      invalid
        ? [
            [1, prefix - 1],
            [2, prefix - 1],
          ]
        : [],
    );
  } else if (group === "wp3-draft") {
    const first = id === "fallback" ? 1 : 2;
    checkDecodes(id, events, [
      [1, range(first)],
      [0, range(limits.geth).slice(first)],
    ]);
  } else if (id === "overlap-bad-witness") {
    checkDecodes(id, events, [[1, [0]]]);
  } else if (group === "wp3-recovery" || group === "boundaries") {
    checkDecodes(
      id,
      events,
      range(limits.geth / 4).map((i) => [i + 1, range(4)]),
    );
  } else checkDecodes(id, events, id === "view" ? [[0, [2]]] : []);
  if (group !== "wp3-recovery" && group !== "boundaries") {
    limits.reader = group === "wp3-draft" ? 0 : limits.geth;
  } else if (group === "wp3-recovery") {
    limits.reader = Math.min(limits.geth, 4);
  }
  checkExecution(group, id, events, limits);
  checkOrigin(group, id, events);
  checkCopies(id, events);
  calibrate(events, limits);
  for (const [key, value] of Object.entries(limits)) budget(events, key, value);
  budgets.push({ id, limits, journal: { ...journal, ...extraReads } });
  for (const name of [
    "copy",
    "envelope-copy",
    "draft-copy",
    "copy-frame",
    "copy-signature",
    "copy-key",
    "copy-reveal",
    "copy-map",
  ]) {
    const calls = events.filter((e) => e.event === name);
    const sum = (list) => list.reduce((n, e) => n + e.bytes, 0);
    const bytes = sum(calls);
    const database = sum(calls.filter((e) => e.site.startsWith("storage.")));
    copies.push({ id, name, bytes, database, other: bytes - database });
  }
  for (const e of events.filter((e) => e.event === "fields")) {
    const caller = e.site.split(" ")[1];
    assert(
      !/CheckAuctionResult|CheckAuthorizedResult|importRecord|decodeResultMaterials/.test(caller),
      id + " unnecessary witness export",
    );
  }
}
save("controls", checks);
save("physical", physical);
save("journal-controls", guards);
save("rejections", rejections);
save("budgets", budgets);
save("copies", copies);
save("cases", manifest);
save("trace", trace);
save("semantics", semantics);
save("totals", totals);
