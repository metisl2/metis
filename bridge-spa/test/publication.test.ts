import assert from "node:assert/strict";
import test from "node:test";
import { encodeAbiParameters, keccak256, parseAbiParameters, toHex, zeroHash } from "viem";
import { firstAuthentication, readCatalog } from "../e2e/publication.ts";

test("a withdrawn live pointer leaves a valid permanent candidate usable", async () => {
  const latest = { rootRef: toHex(5n, { size: 32 }) };
  const candidates = await Promise.all([
    readCatalog(Response.json(latest), "latest"),
    readCatalog(Response.json(null), "live"),
  ]);
  assert.deepEqual(candidates, [{ manifest: latest, rootRef: latest.rootRef }, undefined]);
  for (const name of ["latest", "live"] as const) {
    assert.equal(await readCatalog(new Response(null, { status: 404 }), name), undefined);
    await assert.rejects(readCatalog(Response.json({}), name));
    await assert.rejects(readCatalog(new Response(null, { status: 503 }), name));
  }
  await assert.rejects(readCatalog(Response.json(null), "latest"));
});

const proof = (height: bigint) =>
  encodeAbiParameters(parseAbiParameters("uint64,bytes32"), [height, toHex(height, { size: 32 })]);
const first = { transactionHash: toHex(1n, { size: 32 }), args: { proof: proof(104n) } };
const digest = keccak256(first.args.proof);
const later = toHex(2n, { size: 32 });

test("a previously signed delivery keeps the earlier transaction's first authentication", () => {
  for (const submitted of ["0x", proof(103n)] as const)
    assert.equal(firstAuthentication(first, later, submitted, digest).height, 104n);
  assert.throws(() => firstAuthentication(first, later, proof(103n), zeroHash));
});

test("the authenticating transaction must supply the exact proof in its event", () => {
  assert.equal(firstAuthentication(first, first.transactionHash, proof(104n), digest).height, 104n);
  for (const submitted of ["0x", proof(103n)] as const)
    assert.throws(() => firstAuthentication(first, first.transactionHash, submitted, digest));
});
