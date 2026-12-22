import { isHash, type Hash, type Hex, type PublicClient } from "viem";

export type CommonHead = {
  H: number;
  E: number;
  Time: number;
  BlockID: Hash;
  ConsensusRoot: Hash;
  ExecutionHash: Hash;
  ExecutionRoot: Hash;
};

// The wire contract uses both cases. Preserve the original head in SDK results.
export function nativeHead(value: CommonHead | { Head: CommonHead } | { head: CommonHead }) {
  const head = "Head" in value ? value.Head : "head" in value ? value.head : value;
  if (
    !Number.isInteger(head?.H) ||
    head.H < 0 ||
    !Number.isInteger(head.E) ||
    head.E < 0 ||
    !isHash(head.BlockID)
  )
    throw Error("Invalid CommonHead");
  return head;
}

export function sameHead(a: CommonHead, b: CommonHead) {
  return a.H === b.H && a.E === b.E && a.BlockID === b.BlockID;
}

// Only convert safe JSON numbers into quantities. A full-width H is available
// separately on metis_getCommonHead and must never round-trip through Number.
export function headCoordinates({ H, E, BlockID }: CommonHead) {
  if (!Number.isSafeInteger(H) || !Number.isSafeInteger(E)) throw Error("Unsafe installed height");
  return { height: BigInt(H), executionBlock: BigInt(E), blockID: BlockID };
}

export async function readCommonHead(client: PublicClient) {
  const result = await client.request<{
    Method: "metis_getCommonHead";
    Parameters: [];
    ReturnType: (CommonHead & { height: Hex }) | null;
  }>({ method: "metis_getCommonHead", params: [] });
  if (!result) return null;
  const head = nativeHead(result);
  if (!/^0x(0|[1-9a-f][0-9a-f]{0,15})$/i.test(result.height) || Number(result.height) !== head.H)
    throw Error("Inconsistent CommonHead height");
  return { head, height: BigInt(result.height) };
}
