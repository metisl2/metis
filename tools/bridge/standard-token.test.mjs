import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { keccak256, sliceHex } from "viem";
import { standardTokenDeployment } from "./standard-token.mjs";

test("default artifact reproduces the approved CREATE2 factory calldata and token address", () => {
  const v = JSON.parse(
    readFileSync(
      new URL("../../spec/testvectors/bridge/standard-representation.json", import.meta.url),
    ),
  );
  const deployment = standardTokenDeployment(
    v.l1Network,
    v.underlying,
    v.name,
    v.symbol,
    v.decimals,
  );
  assert.equal(deployment.factory, v.factory);
  assert.equal(sliceHex(deployment.data, 0, 32), v.salt);
  assert.equal(keccak256(sliceHex(deployment.data, 32)), v.initCodeHash);
  assert.equal(deployment.address, v.address);
});
