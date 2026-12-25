// Replay a real development acceptance in isolation. Only the receipt sender changes.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { mkdtempSync, readFileSync, symlinkSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { join, resolve } from "node:path";
import { json } from "node:stream/consumers";
import { promisify } from "node:util";
import { prover, upgradeOwner } from "../bridge/accounts.mjs";

const [work, part] = process.argv.slice(2);
const retry = mkdtempSync(join(work, "resume-test."));
for (const file of [
  "source",
  "route.json",
  part + ".inputs.json",
  part + ".blobs",
  part + ".checkpoint.json",
])
  symlinkSync(resolve(work, file), join(retry, file));
const { el0 } = JSON.parse(readFileSync(join(work, "sources.json")));
const saved = readFileSync(join(work, part + ".accepted.json"), "utf8");
const { transactionHash } = JSON.parse(saved);
let wrongSender = true;
const server = createServer(async (req, res) => {
  const request = await json(req);
  assert(!request.method.startsWith("eth_send"), "recovery must not submit transactions");
  const response = await (
    await fetch(el0, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify(request),
    })
  ).json();
  if (request.method === "eth_getTransactionReceipt") {
    assert.equal(response.result.transactionHash, transactionHash);
    assert.equal(response.result.from.toLowerCase(), prover.address.toLowerCase());
    if (wrongSender) response.result.from = upgradeOwner.address;
  }
  res.end(JSON.stringify(response));
});
await new Promise((ready) => server.listen(0, "127.0.0.1", ready));
try {
  const sources = join(retry, "sources.json");
  writeFileSync(sources, JSON.stringify({ el0: "http://127.0.0.1:" + server.address().port }));
  const resume = () =>
    promisify(execFile)(process.execPath, ["tools/da/accept-local.mjs", retry, part, "--resume"], {
      env: { ...process.env, METIS_L1_SOURCES: sources },
    });
  await assert.rejects(resume(), /local settlement signer changed/);
  wrongSender = false;
  await resume();
  assert.equal(readFileSync(join(retry, part + ".accepted.json"), "utf8"), saved);
  console.log("Recovered", transactionHash, "without resubmission and rejected the wrong signer");
} finally {
  server.close();
}
