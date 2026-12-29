// Independent checks for the physical inputs of one measured operation.
import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";

const of = (events, name) => events.filter((e) => e.event === name);
const identity = (e) => [e.buffer, e.height, e.source, e.bytes];

// Only the winning external delivery is in scope. The two bids have their
// own encoding and execution costs, even when the winner misses the cutoff.
export function checkCutoff(id, events) {
  const received = events.filter((e) => e.site.includes("observeDelivery"));
  const keep = Number(["cutoff-inclusive", "cutoff-unreliable-late"].includes(id));
  for (const op of ["scan", "copy", "encode-delivery"])
    assert.equal(of(received, op).length, keep, id + " " + op);
}

export function checkOrigin(group, id, events) {
  const readers = of(events, "reader");
  const scans = of(events, "scan");
  const records = of(events, "record");
  const deliveries = of(events, "delivery").filter((e) => e.source !== "receipt");
  const history = id.startsWith("overlap-") || id === "penalty";
  let selected;
  if (history) {
    // The ancestor used to reconstruct the parent is the first H1 read.
    selected = of(events, "replay").find((e) => e.height === 1);
  } else if (group === "wp3-import" || id === "signed-archive") {
    const source =
      id === "cold" ? "history" : ["alternate", "wal-restart"].includes(id) ? "wal" : "input";
    selected = (id === "cold" ? of(events, "replay") : records).find((e) => e.source === source);
    if (id === "alternate") {
      assert.deepEqual(
        records.map((e) => e.source),
        ["input", "wal"],
        id + " carriers",
      );
      assert.notEqual(records[0].buffer, records[1].buffer);
      assert.deepEqual(
        scans.map(identity),
        records.map(identity).reverse(),
        id + " selection order",
      );
    }
  } else if (id.startsWith("selected-")) {
    const request = id === "selected-request";
    assert.deepEqual(
      records.map((e) => e.source),
      request ? ["input"] : ["input", "wal"],
      id + " carriers",
    );
    if (!request) assert.notEqual(records[0].buffer, records[1].buffer, id + " carriers");
    assert.deepEqual(
      scans.map(identity),
      records
        .map(identity)
        .reverse()
        .slice(0, request ? 0 : id === "selected-opening" ? 1 : 2),
      id + " selection order",
    );
  } else if ((group === "wp3-recovery" || id.startsWith("pending-")) && records.length) {
    selected = records.find((e) => e.source === "sealed");
    assert.deepEqual(scans.map(identity), records.map(identity), id + " journal inputs");
  } else if (id.startsWith("cutoff-")) {
    if (scans.length) {
      const copy = of(events, "copy")[0];
      assert.equal(copy.buffer, deliveries[0].buffer, id + " submitted frame");
      assert.notEqual(scans[0].buffer, copy.buffer, id + " isolated frame");
      assert.equal(scans[0].bytes, copy.bytes, id + " snapshot length");
    }
  } else if (deliveries.length) {
    // The first accepted inbound frame survives an ACK loss. The sender,
    // retransmission and the durable receipt are separate obligations.
    selected = deliveries.find((e) => e.site.includes("recordDirect")) ?? deliveries[0];
    assert.deepEqual(scans.map(identity), deliveries.map(identity), id + " delivery inputs");
  } else if (id !== "view") {
    selected = scans[0];
  }
  if (!readers.length) return;
  if (["stored", "conditional", "view"].includes(id)) {
    // The first two views predate the measured operation. The public view
    // is isolated after scanning the caller's mutable field.
    const provided = of(events, "provided");
    assert.equal(provided.length, 1, id + " provided owner");
    assert(
      provided[0].buffer && events.indexOf(provided[0]) < events.indexOf(readers[0]),
      id + " provided input",
    );
    for (const reader of readers)
      assert.deepEqual(identity(reader), identity(provided[0]), id + " supplied owner");
    if (id === "view") assert.notEqual(readers[0].buffer, scans[0].buffer);
  } else {
    assert(selected?.buffer, id + " missing selected input");
    const scan = scans.find((e) => e.buffer === selected.buffer);
    assert(scan, id + " unscanned input");
    assert.deepEqual(identity(scan), identity(selected), id + " selected scan");
    for (const reader of readers)
      assert.deepEqual(identity(reader), identity(selected), id + " selected owner");
  }
  const calls = of(events, "geth").filter((e) => e.owner);
  assert.equal(calls.length, readers.length, id + " reader count");
  for (const [i, r] of readers.entries()) {
    const e = calls[i];
    assert(r.offset >= 8 && r.offset + (r.length ?? 0) <= r.bytes, id + " interval");
    assert.deepEqual(
      [e.buffer, e.bytes],
      [r.child ?? 0, r.length ?? 0],
      id + " physical transaction",
    );
    if (i && readers[i - 1].execution === r.execution && readers[i - 1].index + 1 === r.index) {
      const prior = readers[i - 1];
      assert.equal(r.offset, prior.offset + (prior.length ?? 0), id + " contiguous offsets");
    }
  }
}

// Read numbers distinguish independent obligations even when an iterator
// returns a borrowed value at the same address on the next read.
export function checkAccess(id, events, seals, histories, entries, wal) {
  const paths = {
    schedule: "checkDutySchedule",
    installed: "CheckInstalledDecision",
    sealed: "RecoverResult",
    lock: "prepareResult",
    input: "checkRecoveryHistory",
  };
  for (const [name, sources] of [
    ["sealed", seals],
    ["delivery-history", histories],
    ["history-entry", entries],
  ]) {
    const calls = of(events, name);
    assert.deepEqual(
      calls.map((e) => e.source),
      sources,
      id + " " + name + " sources",
    );
    for (const [i, e] of calls.entries()) {
      assert(e.site.includes(paths[sources[i]]), id + " " + name + " site");
      if (name !== "delivery-history") assert.equal(e.read, i + 1, id + " " + name + " ordinal");
      if (name === "sealed") {
        assert(
          e.buffer && e.bytes > 0 && e.site.startsWith("signer.decodeResultMaterials "),
          id + " sealed data",
        );
        const record = events[events.indexOf(e) + 1];
        assert.equal(record.event, "record", id + " sealed decode");
        assert.equal(record.source, e.source, id + " sealed record");
      } else {
        assert.equal(e.index, 1, id + " history height");
        if (name === "history-entry")
          assert.equal(
            e.bytes,
            id === "cutoff-closed-late"
              ? 0
              : ["direct", "cutoff-inclusive"].includes(id)
                ? 16
                : 472,
            id + " history bytes",
          );
      }
    }
    if (name === "sealed")
      assert.equal(new Set(calls.map((e) => e.buffer)).size, calls.length, id + " sealed reads");
  }
  const gets = of(events, "wal-get");
  assert.equal(gets.length, wal.length, id + " wal-get");
  for (const [i, e] of gets.entries()) {
    assert.equal(e.read, i + 1, id + " WAL ordinal");
    assert(
      e.source === "wal" &&
        e.site.includes(wal[i]) &&
        e.site.includes("readOptional") === (wal[i] !== "restorePending"),
      id + " WAL sites",
    );
    assert(e.bytes > 0 && e.buffer, id + " WAL contents");
  }
  if (wal.length === 2) {
    assert.equal(gets[0].bytes, gets[1].bytes, id + " WAL size");
    assert.notEqual(gets[0].buffer, gets[1].buffer, id + " WAL reads");
  }
}

export function checkExecution(group, id, events, limits) {
  const interval = id === "origin" || id === "queue";
  for (const name of ["interval-parent", "interval-state", "origin-state"])
    limits[name] = Number(interval && (!name.startsWith("origin") || id === "origin"));
  if (interval) {
    const path = events.filter((e) =>
      ["state", "interval-parent", "interval-state", "queue-state", "origin-state"].includes(
        e.event,
      ),
    );
    assert.deepEqual(
      path.map((e) => e.event),
      ["state", "interval-parent", "interval-state", id + "-state", "state"],
      id + " interval order",
    );
    for (const e of path.slice(1, -1)) assert.equal(e.phase, id, id + " interval phase");
  }
  const draft = group === "wp3-draft";
  const positions = [];
  const add = (pass, phase, n) => {
    for (let i = 0; i < n; i++) positions.push([pass, phase, i]);
  };
  if (draft) {
    const runs = {
      trim: [2, 2, 4],
      retry: [2, 2, 5, 5, 4],
      fallback: [1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 0],
    }[id];
    runs.forEach((n, i) => add(i + 1, i % 2 ? "witness" : "main", n));
  } else if (group === "wp3-exec") {
    const applied =
      { stored: 4, conditional: 4, 4096: 4096, last: 4095, nonce64: 65, encoding64: 64 }[id] ?? 0;
    add(1, "main", applied);
    if (limits["witness-state"]) add(2, "witness", applied);
  } else if (id === "penalty" || id.startsWith("overlap-")) {
    add(1, "main", limits.geth);
  } else if (id !== "view") {
    for (let i = 0; i < limits.geth / 4; i++)
      add(i === 1 && id === "origin" ? 3 : i + 1, id === "queue" && i === 1 ? "queue" : "main", 4);
  }
  assert.deepEqual(
    of(events, "apply").map((e) => [e.execution, e.phase, e.index]),
    positions,
    id + " apply positions",
  );
  limits.apply = positions.length;
  // The draft supplies a raw slice before the lazy decoder gets a chance
  // to replace it. Cache hits have a request but no new geth invocation.
  let request;
  for (const e of events) {
    if (e.event === "draft-request" || e.event === "draft-sender") request = e;
    if (e.event !== "geth") continue;
    let phase = "main";
    if (e.execution === 0) phase = draft ? "trim" : undefined;
    if (e.execution === 2 && group === "wp3-exec") phase = "witness";
    if (e.execution === 2 && id === "queue") phase = "queue";
    assert.equal(e.phase, phase, id + " decode phase");
    assert.equal(e.site.includes("skipAccountSuffix"), phase === "trim", id + " trim site");
    if (!e.owner) {
      assert(request && request.buffer, id + " missing draft source");
      assert.deepEqual(
        [e.buffer, e.index, e.bytes, e.execution, e.phase],
        [request.buffer, request.index, request.bytes, request.execution, request.phase],
        id + " draft input",
      );
      request = undefined;
    }
  }
}

// One height and one Attempt. Positions in these schedules come from the
// fixture duties, never from the purpose or key returned by the probe.
// O, S, R and N denote Open, Selection, Result and RecoveryNotice. The Bid
// slots cover the base and higher quotes (B/H), the 200 Gwei offer (P)
// and the losing and winning offers (L/W) in the cutoff tests.
const slots = {
  O: "1/1/1",
  B: "2/1/1/1",
  H: "2/1/1/2",
  P: "2/1/1/200",
  L: "2/1/1/10",
  W: "2/1/1/20",
  S: "3/1",
  R: "4/1",
  N: "5/1/1",
};
const expand = (sequence) => [...sequence].map((letter) => slots[letter]);
const height = ["1/1", "2/1", "3/1", "4/1", "5/1"];
const startup = ["1", "2", "3", "4", "5", "1/1"];
const quotes = "2/1/1",
  notices = "5/1";
function signingPlan(id) {
  // ReadIntent, HasSignature, ReadSignature, Reserve, newly dispatched
  // signatures, successful intent/signature Gets, iterated pairs, EOFs.
  switch (id) {
    case "direct":
    case "direct-full":
    case "direct-ack":
    case "submit":
    case "fields":
    case "delivery":
    case "direct-late": {
      const bid = id === "direct" ? "B" : "P";
      const late = id === "direct-late";
      const sign = "O" + bid + "S" + (late ? "" : "R");
      return [
        "RRSOSOR" + bid + "RSON" + (id === "fields" ? "" : bid) + (late ? "" : "RRSO"),
        "RRRSOSORO" + bid + "R" + bid + "SSN" + (late ? "" : "RRR"),
        "O" + bid + "OS" + (late ? "" : "SOR"),
        sign,
        sign,
        "O" + (id === "fields" ? "" : bid) + (late ? "" : "SO"),
        late ? "O" : "OSO",
        "",
        [...height, ...startup, "1/1", ...(late ? [] : [notices, notices])],
      ];
    }
    case "cutoff-inclusive":
    case "cutoff-closed-late":
    case "cutoff-unreliable-late":
    case "cutoff-wrong-descriptor": {
      const finish = id === "cutoff-inclusive" || id === "cutoff-closed-late";
      const sign = finish ? "OLWSR" : "OLWS";
      return [
        "RRSOSORLRWRSONW" + (finish ? "RRSO" : ""),
        "RRRSOSOROLRLWRWSSN" + (finish ? "RRR" : ""),
        finish ? "OLWOSSOR" : "OLWOS",
        sign,
        sign,
        finish ? "OWSO" : "OW",
        finish ? "OSO" : "O",
        "",
        [...height, ...startup, "1/1", "1/1", ...(finish ? [notices, notices] : [])],
      ];
    }
    case "prepared":
    case "direct-promote":
    case "direct-early": {
      const extra = id === "direct-early" ? "P" : "";
      return [
        "OSRSOSORSONSONRSO" + extra + "SONRRSOSON",
        "RRRNNRNRRR",
        "OOOOSSOSONSONSOSONR",
        "OSNR",
        "NR",
        "OSSOSOOSOSSOSO" + extra + "SONSOSON",
        "OOOOSSOSOSONSOSON",
        "NN",
        [notices, notices, notices],
      ];
    }
    case "trim":
    case "retry":
    case "pool":
      return ["R", "RB", "B", "B", "B", "", "", "", [...height, ...startup, quotes]];
    case "fallback":
      return [
        "RRSORS",
        "RRRSORSR",
        "R",
        "R",
        "R",
        "",
        "",
        "",
        [...height, ...startup, "1/1", notices],
      ];
    case "bid":
      return ["B", "", "B", "B", "", "BB", "B", "B", [quotes]];
    case "raise":
    case "expired":
      return ["B", "H", "H", "H", id === "raise" ? "H" : "", "B", "", "B", [quotes]];
    case "resume":
      return ["RRSO", "RR", "SOR", "R", "", "RRSOR", "SOR", "", [notices]];
    case "cold-resume":
      return ["ORRRSO", "RR", "SOR", "R", "", "ORRRSOR", "SOR", "O", [...startup, notices]];
    case "reserved":
      return ["OSRRSO", "R", "SOR", "R", "R", "OSRRSOR", "SO", "", [notices]];
    case "unsigned":
      return ["", "R"];
    case "wal-only":
      return [
        "ROSRR",
        "ROSRRR",
        "",
        "",
        "",
        "",
        "",
        "",
        [...height, ...startup, notices, ...height],
      ];
    case "pending-conflict":
      return ["OS", "RS", "", "", "", "OS"];
    case "pending-alternate":
    case "wal-resume":
    case "wal-cold-resume": {
      const cold = id === "wal-cold-resume";
      const reads = (cold ? "OR" : "") + "OSRSOOSRRRSO";
      return [
        reads,
        "RR",
        "SOSOR",
        "R",
        "",
        reads + "R",
        "SOSOR",
        cold ? "OOSR" : "OSR",
        [...(cold ? startup : []), notices, ...height, notices],
      ];
    }
    default:
      return [];
  }
}

export function checkSlotControl(events) {
  const key = "2/23/7/41";
  assert.deepEqual(
    events.slice(1, -1).map((e) => [e.event, e.slot, e.bytes]),
    [
      ["raw-intent", key, 0],
      ["db-has-intent", key, 0],
      ["db-get-intent", key, 3],
      ["signature", key, 0],
      ["db-has-signature", key, 0],
      ["db-get-signature", key, 2],
      ["db-iter-intent", key, 0],
      ["db-iter-signature", key, 0],
      ["db-end", "2/23/7", 0],
      ["db-has-intent", key, 0],
    ],
    "physical signing control",
  );
  assert(events.at(-2).site.startsWith("storage.checkRetiredSlot "));
}

export function checkSlots(id, events) {
  const [
    intent = "",
    has = "",
    signature = "",
    reserve = "",
    backend = "",
    getIntent = "",
    getSig = "",
    pairs = "",
    ends = [],
  ] = signingPlan(id);
  const keys = (name, expected, rows = of(events, name)) => {
    assert.deepEqual(
      rows.map((e) => [e.index, e.slot]),
      expected.map((k) => [Number(k[0]), k]),
      id + " " + name,
    );
  };
  for (const [name, sequence] of Object.entries({
    intent,
    "has-intent": "",
    "has-signature": has,
    signature,
    reserve,
    backend,
    response: backend,
    "store-signature": backend,
  }))
    keys(name, expand(sequence));

  // One read per logical lookup, plus one locked reread per reservation.
  const interleave = (...names) => events.filter((e) => names.includes(e.event)).map((e) => e.slot);
  const raw = interleave("intent", "reserve");
  keys("locked rereads", raw, of(events, "raw-intent"));
  if (id === "raise" || id === "expired") assert.deepEqual(raw, expand("BH"), id + " price order");
  const retired = ["wal-resume", "wal-cold-resume", "pending-alternate"].includes(id)
    ? expand("OSR")
    : [];
  const direct = (e) => e.site.startsWith("storage.checkRetiredSlot ");
  const probes = of(events, "db-has-intent");
  keys("retirement", retired, probes.filter(direct));
  keys(
    "db-has-intent",
    raw,
    probes.filter((e) => !direct(e)),
  );
  const rows = {
    "db-has-signature": interleave("has-signature", "signature"),
    "db-has-unsigned": [],
    "db-get-intent": expand(getIntent),
    "db-get-signature": expand(getSig),
    "db-get-unsigned": [],
    "db-iter-intent": expand(pairs),
    "db-iter-signature": expand(pairs),
    "db-iter-unsigned": [],
    "db-end": ends,
  };
  for (const [name, list] of Object.entries(rows)) keys(name, list);
  const counts = { "db-has-intent": raw.length + retired.length };
  for (const [name, list] of Object.entries(rows)) counts[name] = list.length;
  for (const [name, n] of Object.entries(counts)) {
    const calls = of(events, name);
    assert.deepEqual(
      calls.map((e) => e.read),
      Array.from({ length: n }, (_, i) => i + 1),
      id + " " + name + " reads",
    );
    for (const e of calls) {
      if (name.startsWith("db-get"))
        assert(
          e.bytes > 0 && e.buffer && e.site.startsWith("storage.readOptional "),
          id + " " + name + " data",
        );
    }
  }
  return {
    ...counts,
    intent: intent.length,
    "has-signature": has.length,
    signature: signature.length,
    reserve: reserve.length,
    backend: backend.length,
    response: backend.length,
  };
}

// Keep actual failures alongside the fixed compatibility outputs. Require
// every refusal from both runs, even for failures with identical state.
export function checkRejections(group, dir) {
  const required = {
    "wp3-import":
      "request signature receipt-error overlap-height overlap-expected overlap-source overlap-opening",
    "wp3-recovery": "expired",
    boundaries:
      "bid-signature bid-opening direct-late overlap-bad-witness selected-signature selected-sidecar selected-opening selected-request pending-conflict cutoff-unreliable-late cutoff-wrong-descriptor",
  };
  const files = (required[group]?.split(" ") ?? []).map((id) => id + ".json").sort();
  for (const pass of ["plain", "observed"])
    assert.deepEqual(
      readdirSync(join(dir, pass + "-rejections")).sort(),
      files,
      group + " rejection cases",
    );
  const rows = files.map((file) => {
    const read = (pass) => JSON.parse(readFileSync(join(dir, pass + "-rejections", file)));
    const reason = read("plain");
    assert(reason && typeof reason === "string");
    assert.equal(read("observed"), reason, file);
    const id = file.slice(0, -5);
    // The two failures wrap the same sentinel. Also check which independent
    // signature actually failed, before application could start.
    if (id === "signature") assert.equal(reason, "METIS_BLOCK_SIGN: invalid signature values");
    if (id === "bid-signature") assert.equal(reason, "METIS_BID_SIGN: invalid signature values");
    if (id === "pending-conflict")
      assert.match(
        reason,
        /conflicting authenticated history.*\n.*METIS_SELECTION_SIGN intent at height 1/,
      );
    if (id === "cutoff-unreliable-late") assert.equal(reason, "delivery outside frozen window");
    if (id === "cutoff-wrong-descriptor") assert.equal(reason, "unattributable delivery");
    return { id, reason };
  });
  assert.equal(
    new Set(rows.filter((e) => e.id.startsWith("overlap-")).map((e) => e.reason)).size,
    group === "wp3-import" ? 4 : group === "boundaries" ? 1 : 0,
    group + " overlap reasons",
  );
  return rows;
}

// Count isolated byte payloads separately from outer Go slices and wire
// outputs. ML-DSA-65 fixtures use 1,952-byte keys and 3,309-byte signatures.
export function checkCopies(id, events) {
  const expected = {
    "signed-archive": [4, 4],
    row: [0, 2],
    "witness-row": [0, 2],
    signed: [6, 6],
    bundle: [7, 8],
    published: [4, 6],
    wal: [6, 6],
    alternate: [8, 8],
    "wal-restart": [4, 6],
    cold: [2, 4],
    signature: [3, 2],
    "receipt-error": [4, 2],
    origin: [6, 8],
    queue: [6, 8],
    penalty: [2, 2],
    "overlap-witness": [4, 4],
    "overlap-local": [4, 4],
    "overlap-source": [2, 2],
    "overlap-bad-witness": [2, 2],
    "overlap-expected": [2, 2],
    delivery: [10, 9],
    direct: [15, 8],
    prepared: [10, 7],
    fields: [11, 9],
    bid: [0, 2],
    raise: [0, 1],
    expired: [0, 1],
    resume: [2, 4],
    "cold-resume": [2, 4],
    "wal-resume": [2, 4],
    "wal-cold-resume": [2, 4],
    "wal-only": [0, 2],
    reserved: [2, 4],
    "direct-full": [19, 8],
    "direct-ack": [19, 8],
    "direct-late": [16, 3],
    "direct-promote": [17, 7],
    "direct-early": [26, 7],
    submit: [16, 9],
    pool: [0, 1],
    trim: [0, 1],
    retry: [0, 1],
    fallback: [1, 5],
    "bid-signature": [3, 2],
    "bid-opening": [3, 2],
    "selected-signature": [3, 2],
    "selected-sidecar": [3, 2],
    "selected-opening": [1, 0],
    "pending-alternate": [4, 6],
    "pending-conflict": [0, 1],
    "cutoff-inclusive": [11, 10],
    "cutoff-closed-late": [11, 10],
    "cutoff-unreliable-late": [8, 5],
    "cutoff-wrong-descriptor": [8, 5],
  };
  const direct = ["direct", "direct-full", "direct-ack", "direct-late"].includes(id);
  const offers = ["fields", "delivery", "submit"].includes(id);
  const retained = id.startsWith("cutoff-") ? 2 : Number(direct || offers);
  const [signatures, keys] = expected[id] ?? [0, 0];
  const sites = copySites(id);
  for (const [kind, lengths] of Object.entries({
    map: Array(retained).fill(3309),
    signature: Array(signatures).fill(3309),
    key: Array(keys).fill(1952),
    reveal: id === "witness-row" ? [1952, 3309, 1952, 3309] : [],
  })) {
    const name = "copy-" + kind;
    const calls = of(events, name).filter((e) => e.bytes);
    assert.deepEqual(
      calls.map((e) => e.bytes),
      lengths,
      id + " " + name,
    );
    // Equal-sized copies must stay with their consumers, in execution order.
    if (sites[kind]) {
      const label = id + " " + kind + " isolation sites";
      assert.equal(calls.length, sites[kind].length, label);
      for (const [i, { site }] of calls.entries()) {
        const consumer = sites[kind][i];
        assert(
          site.includes(consumer) && !site.includes("prepareResult"),
          label + " expected " + consumer + " at " + i + ", got " + site,
        );
      }
    }
    if (kind === "map")
      for (const e of calls)
        assert(
          e.site.startsWith("signer.ReceiptKey ") &&
            e.site.includes(direct ? "bidIntake).commit" : ".collectBids"),
          id + " retained receipt",
        );
    if (["row", "witness-row"].includes(id))
      assert(
        calls.every((e) => e.site.startsWith("storage.loadSignedMaterials ")),
        id + " database isolation",
      );
  }
  for (const e of of(events, "fields")) {
    const caller = e.site.split(" ")[1];
    assert(!/replayInterval|checkReplayDecision/.test(caller), id + " redundant fields");
    if (of(events, "sealed").length)
      assert(!caller.includes("prepareResult"), id + " locked fields");
  }
}

function copySites(id) {
  const pair = (site) => [site, site];
  const conflict = "SignedRecord.Fields node.(*History).verifyRecordRepresentation ";
  const signed = ["signed", "wal", "alternate"].includes(id);
  const witness = ["origin", "queue", "bundle"].includes(id);
  if (signed || witness || id === "wal-restart" || id === "published") {
    // Both checks call VerifyMaterial. Its caller identifies the consumer.
    const verify = "SignedRecord.Fields consensus.Round.VerifyMaterial ";
    const checks = [verify + "node.(*Node).verify "];
    if (witness) checks.unshift(verify + "consensus.Round.VerifyMaterialWitness");
    if (id === "alternate") checks.unshift(conflict);
    const verification = checks.flatMap(pair);
    const store = pair("SignedRecord.Fields storage.StoreSignedReplay ");
    return {
      key: [
        ...verification,
        ...pair("SignedRecord.SignerKeys node.(*Node).importRecord "),
        ...store,
      ],
      signature: [
        ...(signed || id === "bundle" ? ["SignedRecord.SignedHeader "] : []),
        ...verification,
        ...(signed ? ["SignedHeader.Clone "] : []),
        ...store,
      ],
    };
  }
  if (
    id.endsWith("resume") ||
    ["reserved", "wal-only", "pending-alternate", "pending-conflict"].includes(id)
  ) {
    const key = ["signer.(*Signer).Key node.(*Node).withProductionRecovery "];
    if (id === "pending-conflict") return { key };
    key.push("signer.(*Signer).Key consensus.(*Auction).RecoverResult ");
    if (id === "wal-only") return { key };
    const fields = "SignedRecord.Fields consensus.(*Auction).RecoverResult ";
    const alternate = id === "pending-alternate" ? pair(conflict) : [];
    return {
      key: [...key, ...pair(fields), ...alternate],
      signature: [
        fields,
        "SignedRecord.WithSignature consensus.(*Auction).RecoverResult ",
        ...alternate,
      ],
    };
  }
  return {};
}
