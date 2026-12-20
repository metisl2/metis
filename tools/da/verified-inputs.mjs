import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { parseProtocolJSON } from "./protocol-json.mjs";

// Reopen the actual Blobs and bind their KZG hashes and decoded records to
// the ordered journal before pinning a development proof or exporting it.
export function readVerifiedInputs(work, name, network) {
  const inputs = parseProtocolJSON(readFileSync(join(work, name + ".inputs.json")));
  const blobCount = inputs.Prepared.reduce((sum, p) => sum + p.BlobVersionedHashes.length, 0);
  const verified = JSON.parse(
    execFileSync(
      "cargo",
      [
        "run",
        "--locked",
        "--quiet",
        "-p",
        "metis-da-blob",
        "--bin",
        "verify-da",
        "--",
        join(work, name + ".inputs.json"),
        join(work, name + ".blobs"),
      ],
      { encoding: "utf8" },
    ),
  );
  assert.deepEqual(verified, {
    network,
    batches: inputs.Prepared.map(({ ID }) => ID),
    range: inputs.Range,
    blobCount,
    batchCommitment: inputs.BatchCommitment,
    replayCommitment: inputs.ReplayCommitment,
    rangePublicationCommitment: inputs.RangePublicationCommitment,
  });
  return { inputs, blobCount };
}
