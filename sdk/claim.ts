import {
  decodeFunctionResult,
  encodeFunctionData,
  parseAbi,
  zeroAddress,
  type Address,
  type Hash,
  type PublicClient,
} from "viem";

const fees = parseAbi([
  "function owner() view returns (address)",
  "function claimableETHWei() view returns (uint256)",
  "function claimETH(address,uint256)",
]);

/** Fix both debt and authority at the same installed block. The Owner signs independently. */
export async function prepareFeeClaim(
  client: PublicClient,
  view: Hash,
  ledger: Address,
  recipient: Address,
  amount?: bigint,
) {
  if (recipient === zeroAddress) throw Error("invalid claim recipient");
  const read = async (data: Hash) => {
    const { data: result } = await client.call({
      to: ledger,
      data,
      blockHash: view,
      requireCanonical: true,
    });
    if (!result) throw Error("missing claim state");
    return result;
  };
  const owner = decodeFunctionResult({
    abi: fees,
    functionName: "owner",
    data: await read(encodeFunctionData({ abi: fees, functionName: "owner" })),
  });
  const available = decodeFunctionResult({
    abi: fees,
    functionName: "claimableETHWei",
    data: await read(encodeFunctionData({ abi: fees, functionName: "claimableETHWei" })),
  });
  const value = amount ?? available;
  if (owner === zeroAddress || value <= 0n || value > available)
    throw Error("unavailable fee claim");
  return {
    from: owner,
    to: ledger,
    value: 0n,
    data: encodeFunctionData({
      abi: fees,
      functionName: "claimETH",
      args: [recipient, value],
    }),
  };
}
