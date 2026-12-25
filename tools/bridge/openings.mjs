import assert from "node:assert/strict";
import { encodeAbiParameters, keccak256, parseAbiParameters } from "viem";
import { storageTail } from "@metisl2/sdk/outbox-opening";
import { acceptedSlots } from "../da/accepted-layout.mjs";

function field(p, key) {
  const matches = p.storageProof.filter((r) => BigInt(r.key) === BigInt(key));
  assert.equal(matches.length, 1, "missing or duplicate storage opening");
  return matches[0];
}
const key = (k, p) =>
  keccak256(encodeAbiParameters(parseAbiParameters("bytes32,uint256"), [k, BigInt(p)]));
export const genericSlot = (domain) => key(domain, 2);
export const routeSlot = (domain, commitment) => key(commitment, key(domain, 1));
export function single(p, slot, expected) {
  const { proof, value } = field(p, slot);
  assert.equal(BigInt(value), expected);
  return { account: p.accountProof, value: proof };
}
export function bootstrap(p, height) {
  const slots = acceptedSlots(height);
  const paths = [...slots.config, ...slots.record].map((k) => field(p, k).proof);
  assert.equal(paths.length, 14);
  return {
    account: p.accountProof,
    values: paths.map((path, i) => (i ? storageTail(paths[0], path) : path)),
  };
}
