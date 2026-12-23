import {
  decodeAbiParameters,
  decodeEventLog,
  encodeAbiParameters,
  encodeFunctionData,
  erc20Abi,
  isAddressEqual,
  isAddress,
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
  bridgeStatus,
  isTerminal,
  type MessageStatus,
  messageIdentity,
  genericKind,
} from "./bridge.ts";

export type Direction = "e2m" | "m2e";
export type BridgeTx = { to: Address; value: bigint; data: Hex };

const outboxABI = parseAbi([
  "struct Fee {uint64 feeVersion; uint256 amountWei; uint64 canonicalMessageBytes; uint64 serviceGasUnits;}",
  "function quoteAssetFee(bytes32 asset,uint32 version) view returns (bytes32 domain,bytes32 mappingCommitment,Fee fee)",
  "function maxTargetGas() view returns (uint64)",
  "function maxDataBytes() view returns (uint64)",
  "function sendingPaused() view returns (bool)",
  "function sendAsset(bytes32 asset,uint32 version,uint256 amount,address recipient,address refundRecipient,bytes32 expectedDomain,uint64 expectedVersion) payable returns (bytes32)",
  "function quoteGenericFee(address target,bytes data,uint64 gasLimit) view returns (bytes32 domain,uint256 fee,uint64 version,uint64 canonicalMessageBytes,uint64 serviceGasUnits)",
  "function sendGeneric(address target,bytes data,uint64 gasLimit,bytes32 expectedDomain,uint64 expectedVersion) payable returns (bytes32)",
]);
export const assetRouteABI = parseAbi([
  "struct Route {bytes32 commitment; address token; address adapter; uint8 directions; address l1Escrow; uint8 assetType;}",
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

export async function readSendingPaused(client: PublicClient, address: Address, blockHash: Hash) {
  return client.readContract({
    address,
    abi: outboxABI,
    functionName: "sendingPaused",
    blockHash,
    requireCanonical: true,
  });
}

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
  const [[domain, mappingCommitment, quote], route, paused] = await Promise.all([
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
    readSendingPaused(client, input.outbox, head.hash),
  ]);
  if (paused) throw Error("Bridge sending is paused");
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
      const [enabled, closure] = await Promise.all([
        routeSlot("METIS_ASSET_SEND_ENABLED_V1"),
        routeSlot("METIS_ASSET_CLOSURE_SLOT_V1"),
      ]);
      if (enabled !== mappingCommitment || closure !== zeroHash)
        throw Error("asset sending is disabled or closed");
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

export async function readGenericLimits(client: PublicClient, address: Address, blockHash: Hash) {
  const fixed = { address, abi: outboxABI, blockHash, requireCanonical: true } as const;
  const [maxTargetGas, maxDataBytes] = await Promise.all([
    client.readContract({ ...fixed, functionName: "maxTargetGas" }),
    client.readContract({ ...fixed, functionName: "maxDataBytes" }),
  ]);
  return { maxTargetGas, maxDataBytes };
}

export type GenericLimits = Awaited<ReturnType<typeof readGenericLimits>>;

export class GenericLimitExceeded extends Error {
  readonly limits: GenericLimits;
  constructor(limits: GenericLimits) {
    super(
      `Generic limit exceeded. Maximum target gas ${limits.maxTargetGas}, calldata ${limits.maxDataBytes} bytes`,
    );
    this.limits = limits;
  }
}

export async function prepareGenericSend(
  client: PublicClient,
  input: { outbox: Address; target: Address; data: Hex; targetGasLimit: bigint },
) {
  const args = [input.target, input.data, input.targetGasLimit] as const;
  const { hash: blockHash } = await client.getBlock();
  const limits = await readGenericLimits(client, input.outbox, blockHash);
  if (
    input.targetGasLimit > limits.maxTargetGas ||
    BigInt((input.data.length - 2) / 2) > limits.maxDataBytes
  )
    throw new GenericLimitExceeded(limits);
  const [[domain, fee, feeVersion, canonicalMessageBytes, serviceGasUnits], paused] =
    await Promise.all([
      client.readContract({
        address: input.outbox,
        abi: outboxABI,
        functionName: "quoteGenericFee",
        args,
        blockHash,
        requireCanonical: true,
      }),
      readSendingPaused(client, input.outbox, blockHash),
    ]);
  if (paused) throw Error("Bridge sending is paused");
  const transaction: BridgeTx = {
    to: input.outbox,
    value: fee,
    data: encodeFunctionData({
      abi: outboxABI,
      functionName: "sendGeneric",
      args: [...args, domain, feeVersion],
    }),
  };
  return {
    transaction,
    domain,
    fee,
    feeVersion,
    canonicalMessageBytes,
    serviceGasUnits,
    ...limits,
  };
}

type MessageSource = { direction: Direction; domain: Hash };

/** A raw parse has no source authority. Supply the approved route to check the fee basis. */
export function parseWalletMessage(envelope: Hex, source?: MessageSource) {
  const decoded = bridgeEnvelope(envelope);
  const [sourceDomain, sourceNonce, sourceSender, kind, fee, payload] = decoded;
  if (source) {
    if (sourceDomain !== source.domain) throw Error("Source domain differs from original Envelope");
    if (sourceSender === zeroAddress) throw Error("invalid source sender");
    if (
      source.direction === "e2m"
        ? fee.canonicalMessageBytes !== BigInt((envelope.length - 2) / 2)
        : fee.canonicalMessageBytes !== 0n || fee.serviceGasUnits !== 0n
    )
      throw Error("invalid bridge fee basis");
  }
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
    if (
      encodeAbiParameters(assetType, [asset]) !== payload ||
      asset.direction > 1 ||
      (source &&
        (asset.direction !== (source.direction === "e2m" ? 0 : 1) ||
          asset.assetId === zeroHash ||
          asset.amount === 0n ||
          asset.recipient === zeroAddress ||
          asset.refundRecipient === zeroAddress))
    )
      throw Error("invalid asset payload");
    return { ...base, kind: "asset" as const, asset };
  }
  if (kind === genericKind) {
    const generic = decodeAbiParameters(actionType, payload);
    if (encodeAbiParameters(actionType, generic) !== payload)
      throw Error("invalid generic payload");
    const [{ target, data, targetGasLimit }] = generic;
    if (source && target === zeroAddress) throw Error("invalid generic target");
    if (source?.direction === "e2m" && fee.serviceGasUnits !== targetGasLimit)
      throw Error("invalid Generic fee units");
    return { ...base, kind: "generic" as const, generic: { target, data, targetGasLimit } };
  }
  throw Error("unknown bridge message kind");
}
export type WalletMessage = ReturnType<typeof parseWalletMessage>;

/** Bind the indexed MessageAppended fields to the original source bytes. */
export function parseAppendedMessage(
  args: { messageID: Hash; sourceDomain: Hash; sourceNonce: bigint; envelope: Hex },
  source?: MessageSource,
) {
  const message = parseWalletMessage(args.envelope, source);
  if (
    message.messageID !== args.messageID ||
    message.sourceDomain !== args.sourceDomain ||
    message.sourceNonce !== args.sourceNonce
  )
    throw Error("source event differs from canonical envelope");
  return message;
}

export function parseBridgeReceipt(
  receipt: Pick<TransactionReceipt, "status"> & {
    logs: readonly Pick<Log, "address" | "topics" | "data">[];
  },
  outbox: Address,
  source?: MessageSource,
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
      return parseAppendedMessage(args, source);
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
      estimatedOpenTime: Hex;
      productionSource: "validator" | "auction";
      coinbase: Address;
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
  const fee = await client.estimateFeesPerGas({ type: "eip1559", chain: null });
  // A zero gas limit lets the Metis node estimate against the next NORMAL.
  // Simulating the previous Coinbase could revert or cap this estimate.
  const gas = onMetis ? 0n : await client.estimateGas({ ...tx, account, ...fee });
  const priced = {
    gas,
    maxFeePerGas: fee.maxFeePerGas,
    maxPriorityFeePerGas: fee.maxPriorityFeePerGas,
  };
  if (!onMetis) {
    await client.call({ ...tx, account, ...priced });
    return { ...priced, execution: gas * priced.maxFeePerGas, da: 0n, metis: undefined };
  }
  // The node decodes the full typed envelope, including its three signature fields.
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
    estimatedOpenTime: BigInt(quote.estimatedOpenTime),
    productionSource: quote.productionSource,
    coinbase: quote.coinbase,
    protocolVersion: BigInt(quote.protocolVersion),
  };
  if (
    !isHash(metis.parentBlockId) ||
    metis.parentBlockId === zeroHash ||
    metis.height <= 0n ||
    metis.height > maxUint64 ||
    !isAddress(metis.coinbase) ||
    metis.coinbase === zeroAddress ||
    !["auction", "validator"].includes(metis.productionSource) ||
    metis.estimatedOpenTime < 0n ||
    metis.executionTime < metis.estimatedOpenTime ||
    metis.executionTime > metis.estimatedOpenTime + 1n ||
    metis.executionTime <= 0n ||
    metis.executionTime > maxUint64 ||
    metis.protocolVersion !== 1n
  )
    throw Error("unsupported Metis fee estimate context");
  const limit = BigInt(quote.gas);
  if (limit <= 0n || limit > maxUint64) throw Error("invalid Metis gas estimate");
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
  "function messageStatus(bytes32 messageID) view returns (uint8)",
  "function deliveryPaused() view returns (bool)",
  "function retirementCutoff(bytes32 assetId,uint32 version) view returns (uint64)",
]);

type Destination = { target: PublicClient; to: { dispatcher: Address } };

export async function readMessageStatus(
  r: Destination,
  id: Hash,
  blockHash: Hash,
): Promise<MessageStatus> {
  const status = await r.target.readContract({
    address: r.to.dispatcher,
    abi: dispatchABI,
    functionName: "messageStatus",
    args: [id],
    blockHash,
    requireCanonical: true,
  });
  if (status > bridgeStatus.disabled) throw Error("Unsupported bridge message status");
  return status as MessageStatus;
}

export type DeliveryState = {
  blockHash: Hash;
  status: MessageStatus;
  waiting?: "disabled" | "paused" | "target";
  retirement?: boolean;
};

// Keep reversible restrictions separate from terminal results and from proof availability.
export async function deliveryState(r: Destination, m: WalletMessage): Promise<DeliveryState> {
  const { hash: blockHash } = await r.target.getBlock();
  const fixed = { blockHash, requireCanonical: true } as const;
  const dispatcher = { address: r.to.dispatcher, abi: dispatchABI, ...fixed };
  const status = await readMessageStatus(r, m.messageID, blockHash);
  const state = { status, blockHash };
  if (isTerminal(status)) return state;
  if (m.kind === "asset") {
    const cutoff = await r.target.readContract({
      ...dispatcher,
      functionName: "retirementCutoff",
      args: [m.asset.assetId, m.asset.mappingVersion],
    });
    if (m.sourceNonce < cutoff) return { ...state, retirement: true };
  }
  if (status === bridgeStatus.disabled) return { ...state, waiting: "disabled" };
  if (await r.target.readContract({ ...dispatcher, functionName: "deliveryPaused" }))
    return { ...state, waiting: "paused" };
  if (m.kind === "generic") {
    let code = await r.target.getCode({ address: m.generic.target, ...fixed });
    if (code?.length === 48 && code.startsWith("0xef0100"))
      code = await r.target.getCode({ address: ("0x" + code.slice(8)) as Address, ...fixed });
    if (!code || code === "0x") return { ...state, waiting: "target" };
  }
  return state;
}
