import {
  decodeAbiParameters,
  decodeEventLog,
  encodeAbiParameters,
  encodeFunctionData,
  erc20Abi,
  isAddressEqual,
  isHash,
  maxUint64,
  keccak256,
  parseAbi,
  parseAbiItem,
  parseAbiParameters,
  serializeTransaction,
  stringToHex,
  zeroHash,
  toEventSelector,
  zeroAddress,
  type Address,
  type Hash,
  type Hex,
  type Log,
  type PublicClient,
  type TransactionReceipt,
} from "viem";
import {
  actionType,
  assetKind,
  assetType,
  bridgeEnvelope,
  messageIdentity,
  genericKind,
} from "./bridge.ts";

export type Direction = "e2m" | "m2e";
export type BridgeTx = { to: Address; value: bigint; data: Hex };

const outboxABI = parseAbi([
  "struct Fee {uint64 feeVersion; uint256 amountWei; uint64 canonicalMessageBytes; uint64 serviceGasUnits;}",
  "function quoteAssetFee(bytes32 asset,uint32 version) view returns (bytes32 domain,bytes32 mappingCommitment,Fee fee)",
  "function sendingPaused() view returns (bool)",
  "function sendAsset(bytes32 asset,uint32 version,uint256 amount,address recipient,address refundRecipient,bytes32 expectedDomain,uint64 expectedVersion) payable returns (bytes32)",
  "function quoteGenericFee(address target,bytes data,uint64 gasLimit) view returns (bytes32 domain,uint256 fee,uint64 version,uint64 canonicalMessageBytes,uint64 serviceGasUnits)",
  "function sendGeneric(address target,bytes data,uint64 gasLimit,bytes32 expectedDomain,uint64 expectedVersion) payable returns (bytes32)",
]);
export const assetRouteABI = parseAbi([
  "struct Route {bytes32 commitment; address token; address adapter; uint64 serviceGasUnits; uint8 directions; address l1Escrow; uint8 assetType;}",
  "function route(bytes32 asset,uint32 version) view returns (Route)",
  "function checkedRoute((bytes32 assetId,uint32 mappingVersion,uint8 direction,uint256 amount,address recipient,address refundRecipient) asset) view returns (Route)",
]);
export const messageAppended = parseAbiItem(
  "event MessageAppended(bytes32 indexed messageID,bytes32 indexed sourceDomain,uint64 indexed sourceNonce,bytes envelope)",
);
const appendedTopic = toEventSelector(messageAppended);
const nativeETH = 2,
  nativeMETIS = 3;

export function isNativePrincipal(direction: Direction, assetType: number) {
  return assetType === (direction === "e2m" ? nativeETH : nativeMETIS);
}

export const bridgeOutcome = {
  pending: 0,
  succeeded: 1,
  genericFailedFinal: 2,
  failedFinal: 3,
} as const;

export async function prepareAssetSend(
  client: PublicClient,
  input: {
    direction: Direction;
    outbox: Address;
    registry: Address;
    escrow?: Address;
    account?: Address;
    assetId: Hash;
    mappingVersion: number;
    amount: bigint;
    recipient: Address;
    refundRecipient: Address;
  },
) {
  if (
    input.amount <= 0n ||
    input.recipient === zeroAddress ||
    input.refundRecipient === zeroAddress
  )
    throw Error("positive principal and nonzero recipients required");
  const args = [input.assetId, input.mappingVersion] as const;
  const inbound = input.direction === "e2m";
  const head = await client.getBlock();
  const fixed = { blockHash: head.hash, requireCanonical: true } as const;
  const [[domain, mappingCommitment, quote], route] = await Promise.all([
    client.readContract({
      address: input.outbox,
      abi: outboxABI,
      functionName: "quoteAssetFee",
      args,
      ...fixed,
    }),
    client.readContract({
      address: input.registry,
      abi: assetRouteABI,
      functionName: "checkedRoute",
      args: [
        {
          assetId: input.assetId,
          mappingVersion: input.mappingVersion,
          direction: inbound ? 0 : 1,
          amount: input.amount,
          recipient: input.recipient,
          refundRecipient: input.refundRecipient,
        },
      ],
      ...fixed,
    }),
  ]);
  if (
    mappingCommitment !== route.commitment ||
    (input.escrow && !isAddressEqual(input.escrow, route.l1Escrow))
  )
    throw Error("source route differs from approved mapping");
  const nativePrincipal = isNativePrincipal(input.direction, route.assetType);
  const spender = inbound ? route.l1Escrow : input.outbox;
  let approval: BridgeTx | undefined;
  if (input.account && !nativePrincipal) {
    const allowance = await client.readContract({
      address: route.token,
      abi: erc20Abi,
      functionName: "allowance",
      args: [input.account, spender],
      ...fixed,
    });
    if (allowance < input.amount) {
      // An approval succeeds even when the Outbox would reject the subsequent send.
      const routeSlot = (tag: string) =>
        client.getStorageAt({
          address: input.outbox,
          slot: keccak256(
            encodeAbiParameters(parseAbiParameters("bytes32,bytes32,bytes32,uint32"), [
              keccak256(stringToHex(tag)),
              domain,
              ...args,
            ]),
          ),
          ...fixed,
        });
      const [paused, enabled, closure] = await Promise.all([
        client.readContract({
          address: input.outbox,
          abi: outboxABI,
          functionName: "sendingPaused",
          ...fixed,
        }),
        routeSlot("METIS_ASSET_SEND_ENABLED_V1"),
        routeSlot("METIS_ASSET_CLOSURE_SLOT_V1"),
      ]);
      if (paused || enabled !== mappingCommitment || closure !== zeroHash)
        throw Error("asset sending is paused, disabled or closed");
      approval = {
        to: route.token,
        value: 0n,
        data: encodeFunctionData({
          abi: erc20Abi,
          functionName: "approve",
          args: [spender, input.amount],
        }),
      };
    }
  }
  const transaction: BridgeTx = {
    to: input.outbox,
    value: quote.amountWei + (nativePrincipal ? input.amount : 0n),
    data: encodeFunctionData({
      abi: outboxABI,
      functionName: "sendAsset",
      args: [
        ...args,
        input.amount,
        input.recipient,
        input.refundRecipient,
        domain,
        quote.feeVersion,
      ],
    }),
  };
  return {
    transaction,
    approval,
    domain,
    fee: quote.amountWei,
    feeVersion: quote.feeVersion,
    canonicalMessageBytes: quote.canonicalMessageBytes,
    serviceGasUnits: quote.serviceGasUnits,
    mappingCommitment,
    nativePrincipal,
    token: route.token,
    spender,
  };
}

export async function prepareGenericSend(
  client: PublicClient,
  input: { outbox: Address; target: Address; data: Hex; targetGasLimit: bigint },
) {
  const args = [input.target, input.data, input.targetGasLimit] as const;
  const [domain, fee, feeVersion, canonicalMessageBytes, serviceGasUnits] =
    await client.readContract({
      address: input.outbox,
      abi: outboxABI,
      functionName: "quoteGenericFee",
      args,
    });
  const transaction: BridgeTx = {
    to: input.outbox,
    value: fee,
    data: encodeFunctionData({
      abi: outboxABI,
      functionName: "sendGeneric",
      args: [...args, domain, feeVersion],
    }),
  };
  return { transaction, domain, fee, feeVersion, canonicalMessageBytes, serviceGasUnits };
}

export function parseWalletMessage(envelope: Hex) {
  const decoded = bridgeEnvelope(envelope);
  const [sourceDomain, sourceNonce, sourceSender, kind, fee, payload] = decoded;
  const base = {
    messageID: messageIdentity(...decoded),
    envelope,
    sourceDomain,
    sourceNonce,
    sourceSender,
    fee,
  };
  if (kind === assetKind) {
    const [asset] = decodeAbiParameters(assetType, payload);
    if (encodeAbiParameters(assetType, [asset]) !== payload || asset.direction > 1)
      throw Error("invalid asset payload");
    return { ...base, kind: "asset" as const, asset };
  }
  if (kind === genericKind) {
    const generic = decodeAbiParameters(actionType, payload);
    if (encodeAbiParameters(actionType, generic) !== payload)
      throw Error("invalid generic payload");
    const [{ target, data, targetGasLimit }] = generic;
    return { ...base, kind: "generic" as const, generic: { target, data, targetGasLimit } };
  }
  throw Error("unknown bridge message kind");
}
export type WalletMessage = ReturnType<typeof parseWalletMessage>;

export function parseBridgeReceipt(
  receipt: Pick<TransactionReceipt, "status"> & {
    logs: readonly Pick<Log, "address" | "topics" | "data">[];
  },
  outbox: Address,
): WalletMessage[] {
  if (receipt.status !== "success") throw Error("source transaction reverted");
  return receipt.logs
    .filter((log) => isAddressEqual(log.address, outbox) && log.topics[0] === appendedTopic)
    .map((log) => {
      const { args } = decodeEventLog({
        abi: [messageAppended],
        topics: log.topics,
        data: log.data,
      });
      const message = parseWalletMessage(args.envelope);
      if (
        message.messageID !== args.messageID ||
        message.sourceDomain !== args.sourceDomain ||
        message.sourceNonce !== args.sourceNonce
      )
        throw Error("source event differs from canonical envelope");
      return message;
    });
}

type MetisFees = [
  {
    Method: "metis_estimateTransactionFees";
    Parameters: [Address, Hex];
    ReturnType: {
      parentBlockId: Hash;
      height: Hex;
      executionTime: Hex;
      protocolVersion: Hex;
      gas: Hex;
      daFee: Hex;
      executionFeeBudget: Hex;
    };
  },
];
export async function estimateWalletTransaction(
  client: PublicClient,
  chainId: number,
  onMetis: boolean,
  account: Address,
  tx: BridgeTx,
) {
  if (onMetis) await client.call({ ...tx, account });
  const fee = await client.estimateFeesPerGas({ type: "eip1559", chain: null });
  const gas = await client.estimateGas({ ...tx, account, ...fee });
  const priced = {
    gas,
    maxFeePerGas: fee.maxFeePerGas,
    maxPriorityFeePerGas: fee.maxPriorityFeePerGas,
  };
  if (!onMetis) {
    await client.call({ ...tx, account, ...priced });
    return { ...priced, execution: gas * priced.maxFeePerGas, da: 0n, metis: undefined };
  }
  // The sequencer decodes the full typed envelope, including its three signature fields.
  const nonce = await client.getTransactionCount({ address: account, blockTag: "pending" });
  const raw = serializeTransaction(
    { ...tx, ...priced, type: "eip1559", chainId, nonce },
    { r: zeroHash, s: zeroHash, yParity: 0 },
  );
  const quote = await client.request<MetisFees[0]>({
    method: "metis_estimateTransactionFees",
    params: [account, raw],
  });
  const metis = {
    parentBlockId: quote.parentBlockId,
    height: BigInt(quote.height),
    executionTime: BigInt(quote.executionTime),
    protocolVersion: BigInt(quote.protocolVersion),
  };
  if (
    !isHash(metis.parentBlockId) ||
    metis.parentBlockId === zeroHash ||
    metis.height <= 0n ||
    metis.height > maxUint64 ||
    metis.executionTime <= 0n ||
    metis.executionTime > maxUint64 ||
    metis.protocolVersion !== 1n
  )
    throw Error("unsupported Metis fee estimate context");
  const requiredGas = BigInt(quote.gas);
  const limit = requiredGas > gas ? requiredGas : gas;
  const execution = limit * priced.maxFeePerGas;
  if (execution !== BigInt(quote.executionFeeBudget))
    throw Error("inconsistent Metis execution fee budget");
  return {
    ...priced,
    metis,
    gas: limit,
    execution,
    da: BigInt(quote.daFee),
  };
}

const dispatchABI = parseAbi([
  "struct RetirementBoundary {bytes32 sourceDomain; bytes32 outboxInstanceId; bytes32 assetId; uint32 mappingVersion; bytes32 mappingCommitment; uint8 direction; uint64 closeSourceNonce;}",
  "event AssetReceivingRetired(bytes32 indexed id,RetirementBoundary boundary)",
  "function deliveryPaused() view returns (bool)",
]);
// A successful Dispatcher call may intentionally skip an undeliverable message.
export async function waitingForDelivery(
  r: { target: PublicClient; to: { dispatcher: Address; fromBlock: number } },
  m: WalletMessage,
): Promise<"paused" | "target" | undefined> {
  const paused = await r.target.readContract({
    address: r.to.dispatcher,
    abi: dispatchABI,
    functionName: "deliveryPaused",
  });
  if (m.kind === "generic") {
    if (paused) return "paused";
    const code = await r.target.getCode({ address: m.generic.target });
    if (!code || code === "0x") return "target";
    if (code.length === 48 && code.startsWith("0xef0100")) {
      const delegate = await r.target.getCode({ address: ("0x" + code.slice(8)) as Address });
      if (!delegate || delegate === "0x") return "target";
    }
    return;
  }
  if (!paused) return;
  // A retired asset can still be executed during a pause to create its refund entitlement.
  const first = BigInt(r.to.fromBlock);
  for (let end = await r.target.getBlockNumber(); end >= first;) {
    const start = end - first >= 1023n ? end - 1023n : first;
    const events = await r.target.getContractEvents({
      address: r.to.dispatcher,
      abi: dispatchABI,
      eventName: "AssetReceivingRetired",
      strict: true,
      fromBlock: start,
      toBlock: end,
    });
    if (
      events.some(
        ({ args: { boundary } }) =>
          boundary.sourceDomain === m.sourceDomain &&
          boundary.assetId === m.asset.assetId &&
          boundary.mappingVersion === m.asset.mappingVersion &&
          m.sourceNonce < boundary.closeSourceNonce,
      )
    )
      return;
    end = start - 1n;
  }
  return "paused";
}
