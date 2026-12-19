// Prepare independent contract calldata at the projection installed by NORMAL.
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync, mkdtempSync, rmSync } from "node:fs";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { createPublicClient, http, decodeFunctionData } from "viem";
import { bridgeRootIdentityID } from "@metisl2/sdk/bridge";
const [work, rpc, nonce, cacheBlock] = process.argv.slice(2);
const read = (p) => JSON.parse(readFileSync(p));
const abi = (name) => read("contracts/out/" + name + ".sol/" + name + ".json").abi;
const route = {
  ...read(join(work, "wallet-route.json")),
  l1RPC: read(join(work, "sources.json")).el1,
  l2RPC: rpc,
};
const client = createPublicClient({ transport: http(rpc) });
const originCall = {
  address: read("spec/protocol/v1.json").SystemAddresses.L1Origin,
  abi: abi("L1Origin"),
};
const origin = await client.readContract({ ...originCall, functionName: "latest" });
const id = await client.readContract({ ...originCall, functionName: "identity", args: [origin] });
const temp = mkdtempSync(join(tmpdir(), "eviction-proof-"));
try {
  const file = join(temp, "route.json");
  writeFileSync(file, JSON.stringify(route));
  const result = JSON.parse(
    execFileSync("node", [
      "tools/bridge/prepare-execution.mjs",
      file,
      "e2m",
      nonce,
      ...(cacheBlock ? ["cached", cacheBlock] : [id]),
    ]),
  );
  const [identity, proof] = decodeFunctionData({
    abi: abi("L2BridgeDispatcher"),
    data: result.data,
  }).args;
  console.log(
    JSON.stringify({
      ...result,
      ref: proof.originIdentity,
      block: cacheBlock ?? origin.blockHash,
      root: bridgeRootIdentityID(identity),
      count: Number(identity.rootGlobalCount),
    }),
  );
} finally {
  rmSync(temp, { recursive: true, force: true });
}
