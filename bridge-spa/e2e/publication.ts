import assert from "node:assert/strict";
import { isHash, keccak256, type Hash, type Hex } from "viem";
import { decodeAcceptedOpening } from "@metisl2/sdk/static-execution";

export async function readCatalog(response: Response, name: "latest" | "live") {
  if (response.status === 404) return;
  assert.equal(response.status, 200, response.url);
  const manifest = await response.json();
  if (name === "live" && manifest === null) return;
  const { rootRef } = manifest as { rootRef: Hash };
  assert(isHash(rootRef), response.url);
  return { manifest, rootRef };
}

export function firstAuthentication(
  first: { transactionHash: Hash; args: { proof: Hex } },
  transaction: Hash,
  submitted: Hex,
  digest: Hash,
) {
  const opening = decodeAcceptedOpening(first.args.proof);
  if (first.transactionHash === transaction) assert.equal(first.args.proof, submitted);
  assert.equal(keccak256(first.args.proof), digest);
  return opening;
}
