// benchmark-finality.sh supplies a private copy of the pinned geth module.
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";

const work = process.argv[2];
const db = join(work, "geth/ethdb/pebble/pebble.go");
let source = readFileSync(db, "utf8");
for (const [receiver, methods, counter] of [
  ["d *Database", ["Get", "Has"], "Reads"],
  ["d *Database", ["Put", "Delete", "DeleteRange"], "Writes"],
  ["b *batch", ["Put", "Delete", "DeleteRange", "Write"], "Writes"],
]) {
  for (const method of methods) {
    const signature = RegExp.escape(`func (${receiver}) ${method}(`);
    const target = new RegExp(`^${signature}.*\\{$`, "gm");
    assert.equal(
      source.match(target)?.length,
      1,
      `check instrumentation for ${receiver}.${method}`,
    );
    source = source.replace(target, `$&\n\tMetis${counter}.Add(1)`);
  }
}
writeFileSync(db, source + "\nvar MetisReads, MetisWrites atomic.Uint64\n");
const overlay = {
  Replace: {
    [resolve("node/finality_cost_test.go")]: join(import.meta.dirname, "finality_cost_test.go.in"),
  },
};
writeFileSync(join(work, "overlay.json"), JSON.stringify(overlay));
