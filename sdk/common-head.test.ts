import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { createPublicClient, custom, toHex } from "viem";
import { headCoordinates, nativeHead, readCommonHead, sameHead } from "./common-head.ts";
import { getKeyUsage } from "./key-reveal.ts";

test("native RPC preserves the consensus and execution heights in all three wire layouts", async () => {
  const sample = JSON.parse(
    readFileSync(new URL("../spec/testvectors/native-rpc.json", import.meta.url), "utf8"),
  );
  const client = createPublicClient({
    transport: custom({
      async request({ method }) {
        return sample[method];
      },
    }),
  });
  const current = await readCommonHead(client);
  assert.ok(current);
  assert.equal(current.height, 7n);
  const queue = nativeHead(sample.metis_getRequestQueue);
  assert.deepEqual(headCoordinates(queue), {
    height: 7n,
    executionBlock: 6n,
    blockID: toHex(12, { size: 32 }),
  });
  const usage = await getKeyUsage(client, toHex(11, { size: 32 }), 7n);
  assert.equal(usage.sequencerIndex, 0n);
  assert.deepEqual(usage.head, queue);
  assert.ok(sameHead(queue, current.head));
  assert.throws(() => headCoordinates({ ...queue, H: 2 ** 53 }), /Unsafe/);
  assert.throws(() => headCoordinates({ ...queue, E: 2 ** 53 }), /Unsafe/);
});
