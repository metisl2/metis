import assert from "node:assert/strict";
import { writeFileSync } from "node:fs";
import { join, resolve } from "node:path";

const [work, variant] = process.argv.slice(2);
assert.ok(variant === "old" || variant === "current");
const pkg = resolve(work, variant, "internal/l1sync");
const overlay = {
  Replace: {
    [join(pkg, "benchmark_recovery_test.go")]: join(import.meta.dirname, "recovery_test.go.in"),
    [join(pkg, "benchmark_recovery_variant_test.go")]: join(
      import.meta.dirname,
      `${variant}_test.go.in`,
    ),
  },
};
writeFileSync(join(work, `${variant}-overlay.json`), JSON.stringify(overlay));
