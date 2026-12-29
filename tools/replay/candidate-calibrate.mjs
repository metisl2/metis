// Exercise the same command used on the final traces. Only the indicated
// events are changed. Never change a fixture, output or the reference run.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const [root, base] = process.argv.slice(2).map((p) => resolve(p));
const report = [];
const checker = join(import.meta.dirname, "candidate-check.mjs");
function reject(group, id, reason, change, { reference = false } = {}) {
  const source = join(root, group);
  const dir = mkdtempSync(join(tmpdir(), "candidate-check-"));
  try {
    for (const path of ["plain", "observed", "plain-rejections", "observed-rejections"])
      symlinkSync(join(source, path), join(dir, path));
    const input = reference ? join(base, "trace", group) : source;
    const output = reference ? join(dir, "trace", group) : dir;
    if (reference) {
      // Keep both sets of output bytes and the current trace intact.
      mkdirSync(output, { recursive: true });
      symlinkSync(join(input, "plain"), join(output, "plain"));
      symlinkSync(join(source, "events"), join(dir, "events"));
    }
    const rows = readFileSync(join(input, "events"), "utf8")
      .trimEnd()
      .split("\n")
      .map((s) => JSON.parse(s));
    const sample = rows.filter((e) => e.id === id);
    const size = sample.length;
    const before = JSON.stringify(sample);
    const matching = (name) => sample.filter((e) => e.event === name);
    change(sample, matching, rows);
    assert.notEqual(JSON.stringify(sample), before, id + " unchanged control");
    rows.splice(
      rows.findIndex((e) => e.id === id),
      size,
      ...sample,
    );
    writeFileSync(join(output, "events"), rows.map((e) => JSON.stringify(e) + "\n").join(""));
    const test = spawnSync(
      process.execPath,
      [checker, "final", group, dir, join(root, "control.jsonl"), reference ? dir : base],
      { encoding: "utf8" },
    );
    assert(
      test.status === 1 && test.stderr.includes("AssertionError") && test.stderr.includes(reason),
      id + " expected " + reason + "\n" + test.stderr.slice(0, 600),
    );
    report.push({ group, id, reason, rejected: true });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}
reject("wp3-recovery", "reserved", "wp3-recovery reference cases", (sample) => sample.splice(0), {
  reference: true,
});
const retarget = (name, find) => (sample, matching) => {
  const target = matching(name).find(find);
  for (const e of sample.filter(
    (e) => ["reader", "geth", "geth-ok"].includes(e.event) && (e.event === "reader" || e.owner),
  )) {
    e.source = target.source;
    e.height = target.height;
    e[e.event === "reader" ? "buffer" : "owner"] = target.buffer;
  }
};
reject(
  "wp3-import",
  "alternate",
  "alternate selected owner",
  retarget("record", (e) => e.source === "input"),
);
reject(
  "wp3-recovery",
  "wal-resume",
  "wal-resume selected owner",
  retarget("record", (e) => e.source === "wal"),
);
reject(
  "boundaries",
  "direct-ack",
  "direct-ack selected owner",
  retarget("delivery", (e) => e.site.includes("SelectedInput")),
);
reject("wp3-import", "alternate", "alternate physical transaction", (sample, matching) => {
  for (const op of ["geth", "geth-ok"]) matching(op)[0].buffer = matching(op)[1].buffer;
});
reject(
  "wp3-import",
  "overlap-witness",
  "overlap-witness decoded height",
  retarget("record", () => true),
);
reject("wp3-import", "overlap-local", "overlap-local scanned height", (_, matching) => {
  matching("scan")[0].height = 1;
});
reject("wp3-exec", "encoding64", "encoding64 decode positions", (sample) => {
  for (const e of sample)
    if (e.execution === 2 && ["reader", "geth", "geth-error"].includes(e.event)) e.index--;
});
reject("wp3-import", "wal-restart", "wal-restart wal-get", (sample, matching) =>
  sample.splice(sample.indexOf(matching("wal-get")[0]), 1),
);
reject("wp3-recovery", "raise", "raise locked rereads", (_, matching) => {
  for (const e of matching("raw-intent")) e.index = 4;
});
reject("wp3-recovery", "raise", "raise locked rereads", (_, matching) => {
  const [old, raised] = matching("raw-intent");
  raised.slot = old.slot;
});
for (const op of ["response", "signature", "has-signature", "selection"])
  reject("boundaries", "direct-full", "direct-full " + op, (sample, matching) =>
    sample.splice(-1, 0, matching(op)[0]),
  );
for (const [group, id, op] of [
  ["wp2", "row", "copy-key"],
  ["wp3-import", "signed", "copy-signature"],
  ["boundaries", "witness-row", "copy-reveal"],
])
  reject(group, id, id + " " + op, (sample, matching) =>
    sample.splice(sample.indexOf(matching(op)[0]), 1),
  );
// Equal-size substitutions preserve totals and, where applicable, the
// apparent consistency between two correlated observations.
for (const [group, id] of [
  ["wp2-view", "view"],
  ["wp3-exec", "stored"],
  ["wp3-exec", "conditional"],
])
  reject(group, id, id + " supplied owner", (sample) => {
    for (const e of sample) {
      if (e.event === "reader") e.buffer += 100;
      if (e.owner) e.owner += 100;
    }
  });
reject("boundaries", "direct-full", "direct-full draft input", (_, matching) => {
  for (const kind of ["geth", "geth-ok"]) {
    const [a, , b] = matching(kind);
    assert.equal(a.bytes, b.bytes);
    a.buffer = b.buffer;
  }
});
reject("wp3-draft", "trim", "trim decode phase", (_, matching) => {
  for (const kind of ["geth", "geth-ok"])
    matching(kind).find((e) => e.phase === "trim").phase = "witness";
});
reject("wp3-draft", "retry", "retry apply positions", (_, matching) => {
  matching("apply").find((e) => e.phase === "witness").index++;
});
reject("wp3-import", "origin", "origin interval order", (sample, matching) => {
  sample.splice(sample.indexOf(matching("origin-state")[0]), 1);
});
reject("wp3-import", "queue", "queue interval phase", (_, matching) => {
  matching("interval-state")[0].phase = "main";
});
reject("wp3-recovery", "wal-resume", "wal-resume history-entry sources", (_, matching) => {
  const [installed, lock] = matching("history-entry");
  lock.source = installed.source;
  lock.site = installed.site;
});
reject(
  "wp3-recovery",
  "wal-cold-resume",
  "wal-cold-resume history-entry ordinal",
  (_, matching) => {
    matching("history-entry")[1].read = 1;
  },
);
reject("wp3-recovery", "wal-resume", "wal-resume sealed reads", (_, matching) => {
  const [installed, independent] = matching("sealed");
  independent.buffer = installed.buffer;
});
reject("wp3-import", "wal-restart", "wal-restart WAL sites", (_, matching) => {
  const [startup, select] = matching("wal-get");
  select.site = startup.site;
});
for (const op of ["signature", "has-signature", "db-has-signature", "db-get-intent"])
  reject("boundaries", "direct-full", "direct-full " + op, (_, matching) => {
    const rows = matching(op);
    const target = rows.find((e) => e.index === (op === "db-get-intent" ? 1 : 4));
    const selection = rows.find((e) => e.index === 3);
    target.index = selection.index;
    target.slot = selection.slot;
  });
reject("wp3-recovery", "wal-resume", "wal-resume retirement", (sample, matching) => {
  sample.splice(
    sample.indexOf(
      matching("db-has-intent").find((e) => e.site.startsWith("storage.checkRetiredSlot ")),
    ),
    1,
  );
});
for (const op of ["db-iter-intent", "db-iter-signature", "db-end"])
  reject("wp3-recovery", "raise", "raise " + op, (sample, matching) => {
    sample.splice(sample.indexOf(matching(op)[0]), 1);
  });
reject("wp3-import", "signed", "signed key isolation sites", (_, matching) => {
  const keys = matching("copy-key");
  keys[0].site = keys.at(-1).site;
});
reject("wp3-import", "signed", "signed signature isolation sites", (_, matching) => {
  const sig = matching("copy-signature");
  sig[1].site = sig.at(-1).site;
});
// Keep the payloads and byte totals intact, changing only who made a copy.
for (const kind of ["signature", "key"]) {
  for (const id of ["origin", "queue"])
    reject("wp3-import", id, id + " " + kind + " isolation sites", (_, matching) => {
      const calls = matching("copy-" + kind).filter((e) => e.bytes);
      const installation = calls.find((e) => e.site.includes("node.(*Node).verify "));
      const witness = calls.find((e) => e.site.includes("VerifyMaterialWitness"));
      assert.equal(witness.bytes, installation.bytes);
      witness.site = installation.site;
    });
  for (const id of [
    "resume",
    "cold-resume",
    "wal-resume",
    "wal-cold-resume",
    "reserved",
    "pending-alternate",
  ]) {
    const group = id === "pending-alternate" ? "boundaries" : "wp3-recovery";
    reject(group, id, id + " " + kind + " isolation sites", (_, matching) => {
      const copy = matching("copy-" + kind).find(
        (e) => e.bytes && e.site.includes("SignedRecord.Fields "),
      );
      // RecoverResult is still on the stack when the signer holds its lock.
      copy.site = copy.site.replace("SignedRecord.Fields ", "$&signer.(*Signer).prepareResult ");
    });
  }
}
reject("wp3-import", "origin", "origin signature isolation sites", (_, matching) => {
  const calls = matching("copy-signature");
  // Even the per-site counts agree if witness verification and storage swap.
  const first = calls[0];
  const last = calls.at(-1);
  [first.site, last.site] = [last.site, first.site];
});
for (const id of ["direct-full", "submit"])
  reject("boundaries", id, id + " copy-map", (sample, matching) =>
    sample.splice(sample.indexOf(matching("copy-map")[0]), 1),
  );
reject("wp3-import", "signed", "signed descriptor", (sample, matching) =>
  sample.splice(-1, 0, matching("descriptor")[0]),
);
reject("boundaries", "selected-sidecar", "selected-sidecar selection order", (sample, matching) => {
  const [a, b] = matching("scan").map((e) => sample.indexOf(e));
  [sample[a], sample[b]] = [sample[b], sample[a]];
});
reject(
  "boundaries",
  "pending-alternate",
  "pending-alternate selected owner",
  retarget("record", (e) => e.source === "wal"),
);
reject("boundaries", "pending-conflict", "pending-conflict halt", (sample, matching) =>
  sample.splice(sample.indexOf(matching("halt")[0]), 1),
);
reject("boundaries", "cutoff-closed-late", "cutoff-closed-late scan", (sample, _, rows) => {
  const scan = rows.find((e) => e.id === "cutoff-inclusive" && e.event === "scan");
  assert(scan.site.includes("observeDelivery"));
  sample.splice(-1, 0, { ...scan, id: sample[0].id });
});
writeFileSync(
  join(root, "calibration.jsonl"),
  report.map((e) => JSON.stringify(e) + "\n").join(""),
);
