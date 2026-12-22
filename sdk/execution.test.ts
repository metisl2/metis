import assert from "node:assert/strict";
import test from "node:test";
import {
  encodeExecutionUpdate,
  encodeDAPricing,
  encodeKeyRevealTimeout,
  getExecutionConfig,
} from "./execution.ts";
import { createPublicClient, custom, encodeFunctionData, parseAbi } from "viem";

test("Execution governance uses exact u64 quantities and zero for omitted fields", async () => {
  const max = (1n << 63n) - 1n;
  assert.equal(
    encodeExecutionUpdate({ targetGasLimit: max, maxCandidateBytes: 2097152n }),
    encodeFunctionData({
      abi: parseAbi(["function proposeExecutionLimits((uint64,uint64,uint64))"]),
      args: [[max, 0n, 2097152n]],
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

test("DA pricing and Key Reveal timeout encode only the named input fields", () => {
  const pricing = {
    blobWeight: 1n,
    executionWeight: 2n,
    ethToMetisRate: 3n,
    minPriceWei: 4n,
    maxPriceWei: 5n,
  };
  assert.equal(
    encodeDAPricing(pricing),
    encodeFunctionData({
      abi: parseAbi(["function proposeDAPricing((uint64,uint64,uint64,uint64,uint64))"]),
      args: [[1n, 2n, 3n, 4n, 5n]],
    }),
  );
  for (const invalid of [
    { blobWeight: 0n, executionWeight: 0n },
    { ethToMetisRate: 0n },
    { maxPriceWei: 3n },
  ])
    assert.throws(() => encodeDAPricing({ ...pricing, ...invalid }), RangeError);
  assert.equal(
    encodeKeyRevealTimeout(2n),
    encodeFunctionData({
      abi: parseAbi(["function proposeKeyRevealTimeout(uint64)"]),
      args: [2n],
    }),
  );
  for (const invalid of [1n, 1n << 63n])
    assert.throws(() => encodeKeyRevealTimeout(invalid), RangeError);
});
