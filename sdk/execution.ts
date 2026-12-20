import { encodeFunctionData, maxUint64, parseAbi, toHex, type Hex, type PublicClient } from "viem";

const hubABI = parseAbi([
  "function setParameters(uint64 family,uint64[5] values) returns (uint64 sequence)",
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

export function encodeSetParameters(
  family: bigint,
  values: readonly [bigint, bigint, bigint, bigint, bigint],
) {
  if (values.length !== 5 || values.some((v) => typeof v !== "bigint" || v < 0n || v > maxUint64))
    throw new RangeError("Provide five uint64 parameter values");
  if (family === 2n) {
    const [minBond, maxBid, slashBPS, maxBond, boostBPS] = values;
    if (!minBond || !maxBid || slashBPS > 10_000n || maxBond <= minBond || boostBPS > 2_000n)
      throw new RangeError("Invalid Bond, bid, slash or boost");
  }
  if (family === 3n) {
    const [, jail, delay, reservedA, reservedB] = values;
    if (jail >= 1n << 63n || delay >= 1n << 63n || reservedA || reservedB)
      throw new RangeError("Invalid duration or reserved parameter");
  }
  return encodeFunctionData({ abi: hubABI, functionName: "setParameters", args: [family, values] });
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
  return [5n, [targetGasLimit, maxTransactions, maxCandidateBytes, 0n, 0n]] as const;
}
