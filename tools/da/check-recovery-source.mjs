// At this view the only complete Batch covers H1-H2 with one Blob.
// Keep the official log, receipt and block intact, but return corrupt Blob bytes.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { once } from "node:events";
import { writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { join } from "node:path";
import { promisify } from "node:util";

export async function checkRecoverySource(work, route, view, batch, expected) {
  let original;
  let mirrorReads = 0;
  const server = createServer(async (request, response) => {
    // Recovery pauses between requests for independent imports. Do not reuse
    // the proxy connection across those pauses.
    response.setHeader("Connection", "close");
    try {
      if (request.url === "/batches/" + batch + "/blobs/0") {
        assert(original);
        mirrorReads++;
        response.end(original);
        return;
      }
      const upstream = await fetch(new URL(request.url, route.beacon), {
        headers: { accept: "application/json" },
      });
      response.statusCode = upstream.status;
      if (upstream.ok && request.url.startsWith("/eth/v1/beacon/blobs/")) {
        const body = await upstream.json();
        assert.equal(body.data.length, 1);
        original = Buffer.from(body.data[0].slice(2), "hex");
        const corrupt = Buffer.from(original);
        corrupt[1] ^= 1;
        response.end(JSON.stringify({ ...body, data: ["0x" + corrupt.toString("hex")] }));
      } else {
        response.end(await upstream.text());
      }
    } catch (error) {
      response.statusCode = 500;
      response.end(error.message);
    }
  });
  server.listen(0, "127.0.0.1");
  try {
    await once(server, "listening");
    const origin = "http://127.0.0.1:" + server.address().port;
    const config = join(work, "recovery-source.json");
    const recover = async (archives) => {
      writeFileSync(config, JSON.stringify({ ...route, beacon: origin, archives }));
      const { stdout } = await promisify(execFile)(process.execPath, [
        "tools/da/derive.mjs",
        config,
        join(work, "source"),
        join(work, "mirror-recovery"),
        join(work, "history"),
        "--records",
        join(work, "history"),
        "--prepared-index",
        join(work, "first.json"),
        "--prepared-index",
        join(work, "tail.jsonl"),
        "--at",
        view,
      ]);
      return JSON.parse(stdout);
    };
    const missing = await recover([]);
    assert.deepEqual(missing.unavailable, [batch]);
    assert.equal(missing.verifiedReplay, null);
    assert.deepEqual(missing.next, {
      height: 1,
      reason: "validationFailed",
      batchID: batch,
      startHeight: 1,
      endHeight: 2,
      blobIndex: 0,
    });
    const recovered = await recover([origin]);
    assert.deepEqual(recovered.heights, expected);
    assert.deepEqual(recovered.unavailable, []);
    assert.equal(mirrorReads, 1);
  } finally {
    server.close();
  }
}
