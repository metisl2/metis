import assert from "node:assert/strict";
import test from "node:test";
import { encodeExecutionUpdate, encodeSetParameters, getExecutionConfig } from "./execution.ts";
import { createPublicClient, custom, encodeFunctionData, parseAbi } from "viem";

test("Execution governance uses exact u64 quantities and zero for omitted fields", async () => {
  const max = (1n << 63n) - 1n;
  const args = encodeExecutionUpdate({ targetGasLimit: max, maxCandidateBytes: 2097152n });
  assert.deepEqual(args, [5n, [max, 0n, 2097152n, 0n, 0n]]);
  assert.equal(
    encodeSetParameters(args[0], args[1]),
    encodeFunctionData({
      abi: parseAbi(["function setParameters(uint64,uint64[5])"]),
      args: [5n, [max, 0n, 2097152n, 0n, 0n]],
    }),
  );
  for (const update of [
    {},
    { targetGasLimit: max + 1n },
    { targetGasLimit: -1n },
    { maxTransactions: 0n },
    { maxTransactions: 65537n },
    { maxCandidateBytes: 8388609n },
    { targetGasLimit: 1.5 as unknown as bigint },
  ])
    assert.throws(() => encodeExecutionUpdate(update), RangeError);
  const client = createPublicClient({
    transport: custom({
      request: async ({ method, params }) => {
        assert.equal(method, "metis_getNativeConfig");
        assert.deepEqual(params, ["0x64"]);
        return {
          execution: {
            currentGasLimit: "0x3938700",
            targetGasLimit: "0x7fffffffffffffff",
            limits: { maxGasLimit: "0x7fffffffffffffff" },
          },
        };
      },
    }),
  });
  const config = await getExecutionConfig(client, 100n);
  assert.equal(config.targetGasLimit, max);
  assert.equal(config.limits.maxGasLimit, max);
  assert.throws(() => encodeExecutionUpdate({ targetGasLimit: max }, config), RangeError);
});
