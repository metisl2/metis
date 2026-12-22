import { encodeFunctionData, maxUint64, parseAbi, toHex, type Hex, type PublicClient } from "viem";

const hubABI = parseAbi([
  "function proposeDAPricing((uint64 blobWeight,uint64 executionWeight,uint64 ethToMetisRate,uint64 minPriceWei,uint64 maxPriceWei) pricing) returns (uint64)",
  "function proposeAuctionParameters((uint64 minBondGwei,uint64 maxBidGwei,uint64 slashBPS,uint64 maxBondGwei,uint64 maxBondBoostBPS) params) returns (uint64)",
  "function proposeRewardParameters((uint64 fixedRewardGwei,uint64 jailSeconds,uint64 withdrawalDelaySeconds) params) returns (uint64)",
  "function proposeKeyRevealTimeout(uint64 timeoutHeights) returns (uint64)",
  "function proposeExecutionLimits((uint64 targetGasLimit,uint64 maxTransactions,uint64 maxCandidateBytes) limits) returns (uint64)",
]);

export interface ExecutionParametersUpdate {
  targetGasLimit?: bigint;
  maxTransactions?: bigint;
  maxCandidateBytes?: bigint;
}
type Limits =
  | "minGasLimit"
  | "maxGasLimit"
  | "gasLimitBoundDivisor"
  | "minTransactions"
  | "maxEncodedTransactions"
  | "minCandidateBytes"
  | "maxEncodedCandidateBytes"
  | "maxEncodedTxBytes"
  | "maxRlpBlockBytes";
type Config<T> = Record<keyof ExecutionParametersUpdate | "currentGasLimit" | "nextGasLimit", T> & {
  limits: Record<Limits, T>;
};
export type ExecutionConfig = Config<bigint>;

export async function getExecutionConfig(
  client: PublicClient,
  height?: bigint,
): Promise<ExecutionConfig> {
  const { execution } = await client.request<{
    Method: "metis_getNativeConfig";
    Parameters: [Hex?];
    ReturnType: { execution: Config<Hex> };
  }>({ method: "metis_getNativeConfig", params: height === undefined ? [] : [toHex(height)] });
  const { limits, ...values } = execution;
  return { ...quantities(values), limits: quantities(limits) };
}
function quantities<K extends string>(fields: Record<K, Hex>): Record<K, bigint> {
  const result = {} as Record<K, bigint>;
  for (const key in fields) result[key] = BigInt(fields[key]);
  return result;
}

export interface DAPricing {
  blobWeight: bigint;
  executionWeight: bigint;
  ethToMetisRate: bigint;
  minPriceWei: bigint;
  maxPriceWei: bigint;
}

export interface AuctionParameters {
  minBondGwei: bigint;
  maxBidGwei: bigint;
  slashBPS: bigint;
  maxBondGwei: bigint;
  maxBondBoostBPS: bigint;
}

export interface RewardParameters {
  fixedRewardGwei: bigint;
  jailSeconds: bigint;
  withdrawalDelaySeconds: bigint;
}

function checkUint64(...values: bigint[]) {
  if (values.some((v) => typeof v !== "bigint" || v < 0n || v > maxUint64))
    throw new RangeError("Expected uint64 parameters");
}

export function encodeDAPricing(pricing: DAPricing) {
  const { blobWeight, executionWeight, ethToMetisRate, minPriceWei, maxPriceWei } = pricing;
  checkUint64(blobWeight, executionWeight, ethToMetisRate, minPriceWei, maxPriceWei);
  if ((!blobWeight && !executionWeight) || !ethToMetisRate || minPriceWei > maxPriceWei)
    throw new RangeError("Invalid DA weights, conversion rate or price bounds");
  return encodeFunctionData({ abi: hubABI, functionName: "proposeDAPricing", args: [pricing] });
}

export function validateAuctionParameters(params: AuctionParameters) {
  const { minBondGwei, maxBidGwei, slashBPS, maxBondGwei, maxBondBoostBPS } = params;
  checkUint64(minBondGwei, maxBidGwei, slashBPS, maxBondGwei, maxBondBoostBPS);
  if (
    !minBondGwei ||
    !maxBidGwei ||
    slashBPS > 10_000n ||
    maxBondGwei <= minBondGwei ||
    maxBondBoostBPS > 2_000n
  )
    throw new RangeError("Invalid Bond, bid, slash or boost");
}

export function encodeAuctionParameters(params: AuctionParameters) {
  validateAuctionParameters(params);
  return encodeFunctionData({
    abi: hubABI,
    functionName: "proposeAuctionParameters",
    args: [params],
  });
}

export function encodeRewardParameters(params: RewardParameters) {
  const { fixedRewardGwei, jailSeconds, withdrawalDelaySeconds } = params;
  checkUint64(fixedRewardGwei, jailSeconds, withdrawalDelaySeconds);
  if (jailSeconds >= 1n << 63n || withdrawalDelaySeconds >= 1n << 63n)
    throw new RangeError("Invalid duration");
  return encodeFunctionData({
    abi: hubABI,
    functionName: "proposeRewardParameters",
    args: [params],
  });
}

export function encodeKeyRevealTimeout(timeoutHeights: bigint) {
  if (typeof timeoutHeights !== "bigint" || timeoutHeights < 2n || timeoutHeights >= 1n << 63n)
    throw new RangeError("Invalid KeyReveal timeout");
  return encodeFunctionData({
    abi: hubABI,
    functionName: "proposeKeyRevealTimeout",
    args: [timeoutHeights],
  });
}

/** Accepted increases are irreversible. Earlier requests in the same block may
 * change the outcome after preflight. Check metis_getRequest by sequence. */
export function encodeExecutionUpdate(
  update: ExecutionParametersUpdate,
  current?: ExecutionConfig,
) {
  const fields = [
    ["targetGasLimit", 30_000_000n, (1n << 63n) - 1n],
    ["maxTransactions", 1024n, 65536n],
    ["maxCandidateBytes", 1n << 20n, 8n << 20n],
  ] as const;
  for (const [key, min, max] of fields) {
    const value = update[key];
    if (value === undefined) continue;
    if (
      typeof value !== "bigint" ||
      value < min ||
      value > max ||
      (current !== undefined && value <= current[key])
    )
      throw new RangeError(key + " must be a valid irreversible increase");
  }
  const { targetGasLimit = 0n, maxTransactions = 0n, maxCandidateBytes = 0n } = update;
  if (!(targetGasLimit || maxTransactions || maxCandidateBytes))
    throw new RangeError("Supply at least one irreversible increase");
  return encodeFunctionData({
    abi: hubABI,
    functionName: "proposeExecutionLimits",
    args: [{ targetGasLimit, maxTransactions, maxCandidateBytes }],
  });
}
