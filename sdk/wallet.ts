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
  parseAbi,
  parseAbiItem,
  parseAbiParameters,
  serializeTransaction,
  size,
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
  envelopeType,
} from "./bridge.ts";

export type Direction = "e2m" | "m2e";
export type BridgeTx = { to: Address; value: bigint; data: Hex };

export const outboxABI = parseAbi([
  "struct Asset {bytes32 mappingCommitment; uint256 amount; address recipient; address refundRecipient;}",
  "function quoteAsset(Asset asset) view returns (bytes32,uint64,uint256,uint256,address,address,uint8,bool)",
  "function maxTargetGas() view returns (uint64)",
  "function maxDataBytes() view returns (uint64)",
  "function paused() view returns (bool)",
  "function debit(bytes32 id) view returns (uint8)",
  "function sendRoute(bytes32 domain,bytes32 commitment) view returns (uint8,uint64)",
  "function sendAsset(Asset asset,bytes32 expectedDomain,uint64 expectedVersion) payable returns (bytes32)",
  "function quoteGeneric(uint64 targetGas,uint256 dataLength) view returns (bytes32,uint64,uint256,bool,bool)",
  "function sendGeneric(address target,bytes data,uint64 targetGas,bytes32 expectedDomain,uint64 expectedVersion) payable returns (bytes32)",
]);
export const assetRouteABI = parseAbi([
  "function route(bytes32 commitment) view returns (address l1Token,address l2Asset,uint8 kind,uint8 decimals,uint32 generation,uint8 directions)",
]);
export const messageAppended = parseAbiItem(
  "event MessageAppended(bytes32 indexed messageID,uint64 indexed nonce,address indexed sourceSender,uint8 messageType,bytes payload,uint64 feeVersion,uint256 feeAmount)",
);
const appendedTopic = toEventSelector(messageAppended);
const nativeETH = 1,
  nativeMETIS = 2;
export const legacyERC20Kind = 4;

export function supportsAssetDirection(kind: number, mask: number, direction: Direction) {
  if (kind === legacyERC20Kind) return mask === 3;
  return (
    kind >= nativeETH &&
    kind < legacyERC20Kind &&
    mask <= 3 &&
    (mask & (direction === "e2m" ? 1 : 2)) !== 0
  );
}

export function isNativePrincipal(direction: Direction, assetType: number) {
  return assetType === (direction === "e2m" ? nativeETH : nativeMETIS);
}

export async function readSendingPaused(client: PublicClient, address: Address, blockHash: Hash) {
  return client.readContract({
    address,
    abi: outboxABI,
    functionName: "paused",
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
    escrow: Address;
    account: Address;
    domain: Hash;
    mappingCommitment: Hash;
    amount: bigint;
    recipient: Address;
    refundRecipient: Address;
  },
) {
  const { mappingCommitment, amount, recipient, refundRecipient } = input;
  if (
    amount <= 0n ||
    recipient === zeroAddress ||
    refundRecipient === zeroAddress ||
    mappingCommitment === zeroHash
  )
    throw Error("positive principal, mapping and nonzero recipients required");
  const asset = { mappingCommitment, amount, recipient, refundRecipient };
  const inbound = input.direction === "e2m";
  const fixed = { blockHash: (await client.getBlock()).hash, requireCanonical: true } as const;
  const [
    [domain, feeVersion, fee, value, approvalToken, spender, status, paused],
    [l1Token, l2Asset, kind, , , directions],
  ] = await Promise.all([
    client.readContract({
      address: input.outbox,
      abi: outboxABI,
      functionName: "quoteAsset",
      args: [asset],
      ...fixed,
    }),
    client.readContract({
      address: input.registry,
      abi: assetRouteABI,
      functionName: "route",
      args: [mappingCommitment],
      ...fixed,
    }),
  ]);
  if (paused) throw Error("Bridge sending is paused");
  if (status !== 1) throw Error("asset sending is disabled, paused or closed");
  if (
    domain !== input.domain ||
    !feeVersion ||
    !supportsAssetDirection(kind, directions, input.direction) ||
    (l1Token === zeroAddress) !== (kind === nativeETH) ||
    l2Asset === zeroAddress
  )
    throw Error("source route differs from approved mapping");
  const nativePrincipal = isNativePrincipal(input.direction, kind);
  const expectedToken = nativePrincipal ? zeroAddress : inbound ? l1Token : l2Asset;
  const expectedSpender = nativePrincipal ? zeroAddress : inbound ? input.escrow : input.outbox;
  if (
    value !== fee + (nativePrincipal ? amount : 0n) ||
    !isAddressEqual(approvalToken, expectedToken) ||
    !isAddressEqual(spender, expectedSpender) ||
    (!nativePrincipal && spender === zeroAddress)
  )
    throw Error("asset payment or approval differs from route");
  let approval: BridgeTx | undefined;
  if (!nativePrincipal) {
    const allowance = await client.readContract({
      address: approvalToken,
      abi: erc20Abi,
      functionName: "allowance",
      args: [input.account, spender],
      ...fixed,
    });
    if (allowance < amount)
      approval = {
        to: approvalToken,
        value: 0n,
        data: encodeFunctionData({
          abi: erc20Abi,
          functionName: "approve",
          args: [spender, amount],
        }),
      };
  }
  const transaction: BridgeTx = {
    to: input.outbox,
    value,
    data: encodeFunctionData({
      abi: outboxABI,
      functionName: "sendAsset",
      args: [asset, domain, feeVersion],
    }),
  };
  return {
    transaction,
    approval,
    domain,
    fee,
    feeVersion,
    mappingCommitment,
    nativePrincipal,
    legacyToken: kind === legacyERC20Kind ? l2Asset : undefined,
    approvalToken,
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
  input: { outbox: Address; domain: Hash; target: Address; data: Hex; targetGas: bigint },
) {
  if (
    input.target === zeroAddress ||
    input.targetGas <= 0n ||
    !/^0x([0-9a-f]{2})*$/i.test(input.data)
  )
    throw Error("invalid Generic request");
  const args = [input.target, input.data, input.targetGas] as const;
  const { hash: blockHash } = await client.getBlock();
  const limits = await readGenericLimits(client, input.outbox, blockHash);
  if (
    input.targetGas > limits.maxTargetGas ||
    BigInt((input.data.length - 2) / 2) > limits.maxDataBytes
  )
    throw new GenericLimitExceeded(limits);
  const [domain, feeVersion, fee, enabled, paused] = await client.readContract({
    address: input.outbox,
    abi: outboxABI,
    functionName: "quoteGeneric",
    args: [input.targetGas, BigInt((input.data.length - 2) / 2)],
    blockHash,
    requireCanonical: true,
  });
  if (domain !== input.domain || !feeVersion) throw Error("unapproved Generic quote");
  if (paused || !enabled) throw Error("Generic sending is disabled or paused");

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
    ...limits,
  };
}

type MessageSource = { direction: Direction; domain: Hash };

export function parseWalletMessage(envelope: Hex, source: MessageSource & { nonce: bigint }) {
  const decoded = bridgeEnvelope(envelope);
  const [sourceSender, kind, payload] = decoded;
  const base = {
    messageID: messageIdentity(source.domain, source.nonce, ...decoded),
    envelope,
    sourceDomain: source.domain,
    sourceNonce: source.nonce,
    sourceSender,
  };
  if (kind === assetKind) {
    const [mappingCommitment, amount, recipient, refundRecipient] = decodeAbiParameters(
      assetType,
      payload,
    );
    return {
      ...base,
      kind: "asset" as const,
      asset: { mappingCommitment, amount, recipient, refundRecipient },
    };
  }
  const [target, data, targetGas] = decodeAbiParameters(actionType, payload);
  return { ...base, kind: "generic" as const, generic: { target, data, targetGas } };
}

export type WalletMessage = ReturnType<typeof parseWalletMessage>;

type Append = {
  messageID: Hash;
  nonce: bigint;
  sourceSender: Address;
  messageType: number;
  payload: Hex;
  feeVersion: bigint;
  feeAmount: bigint;
};
export function parseAppendedMessage(args: Append, source: MessageSource) {
  const raw = encodeAbiParameters(envelopeType, [
    args.sourceSender,
    args.messageType,
    args.payload,
  ]);
  const message = parseWalletMessage(raw, { ...source, nonce: args.nonce });
  if (message.messageID !== args.messageID || !args.feeVersion)
    throw Error("source event differs from canonical envelope or pricing");
  return { ...message, feeVersion: args.feeVersion, feeAmount: args.feeAmount };
}

export function parseBridgeReceipt(
  receipt: Pick<TransactionReceipt, "status"> &
    Partial<Pick<TransactionReceipt, "blockHash" | "transactionHash">> & {
      logs: readonly (Pick<Log, "address" | "topics" | "data"> & Partial<Pick<Log, "logIndex">>)[];
    },
  outbox: Address,
  source: MessageSource,
) {
  if (receipt.status !== "success") throw Error("source transaction reverted");
  let nextNonce: bigint | undefined;
  return receipt.logs
    .filter((log) => isAddressEqual(log.address, outbox) && log.topics[0] === appendedTopic)
    .map((log) => {
      const { args } = decodeEventLog({
        abi: [messageAppended],
        topics: log.topics,
        data: log.data,
      });
      const eventBody = encodeAbiParameters(parseAbiParameters("uint8,bytes,uint64,uint256"), [
        args.messageType,
        args.payload,
        args.feeVersion,
        args.feeAmount,
      ]);
      if (
        log.topics.length !== 4 ||
        log.data.toLowerCase() !== eventBody ||
        BigInt(log.topics[2]!) !== args.nonce ||
        BigInt(log.topics[3]!) !== BigInt(args.sourceSender)
      )
        throw Error("noncanonical append event");
      if (nextNonce !== undefined && args.nonce !== nextNonce)
        throw Error("inconsistent append positions in source receipt");
      nextNonce = args.nonce + 1n;
      return {
        ...parseAppendedMessage(args, source),
        blockHash: receipt.blockHash,
        transactionHash: receipt.transactionHash,
        logIndex: log.logIndex,
      };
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
      daGasUsed: Hex;
      daGasPrice: Hex;
      daFee: Hex;
      executionFeeBudget: Hex;
      estimatedTotalNetworkFee: Hex;
      requiredBalance: Hex;
    };
  },
];
function feeQuantity(value: Hex) {
  if (typeof value !== "string" || !/^0x(0|[1-9a-f][0-9a-f]*)$/i.test(value))
    throw Error("incomplete Metis fee estimate");
  return BigInt(value);
}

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
    { to: tx.to, data: tx.data, value: tx.value, ...priced, type: "eip1559", chainId, nonce },
    { r: zeroHash, s: zeroHash, yParity: 0 },
  );
  const quote = await client.request<MetisFees[0]>({
    method: "metis_estimateTransactionFees",
    params: [account, raw],
  });
  const metis = {
    parentBlockId: quote.parentBlockId,
    height: feeQuantity(quote.height),
    executionTime: feeQuantity(quote.executionTime),
    estimatedOpenTime: feeQuantity(quote.estimatedOpenTime),
    productionSource: quote.productionSource,
    coinbase: quote.coinbase,
    protocolVersion: feeQuantity(quote.protocolVersion),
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
  const limit = feeQuantity(quote.gas);
  if (limit <= 0n || limit > maxUint64) throw Error("invalid Metis gas estimate");
  const execution = limit * priced.maxFeePerGas;
  if (execution !== feeQuantity(quote.executionFeeBudget))
    throw Error("inconsistent Metis execution fee budget");
  // V1 type 2 with an empty access list. Gas and signature widths do not change the meter.
  const units = 128n + BigInt(size(tx.data));
  const price = feeQuantity(quote.daGasPrice);
  const da = units * price;
  const total = feeQuantity(quote.estimatedTotalNetworkFee);
  if (
    price > maxUint64 ||
    units !== feeQuantity(quote.daGasUsed) ||
    da !== feeQuantity(quote.daFee) ||
    tx.value + execution + da !== feeQuantity(quote.requiredBalance) ||
    total < da ||
    total > execution + da
  )
    throw Error("inconsistent Metis fee estimate");
  return {
    ...priced,
    metis,
    gas: limit,
    execution,
    da,
  };
}

export const dispatchABI = parseAbi([
  "function result(bytes32 id) view returns (uint8,uint64)",
  "function paused() view returns (bool)",
  "function receiveRoute(bytes32 domain,bytes32 commitment) view returns (uint8,uint64)",
  "function isExecutableTarget(address target) view returns (bool)",
  "event MessageExecuted(bytes32 indexed messageId)",
  "event AssetCancelled(bytes32 indexed messageId,uint8 reason,uint64 cutoff)",
  "event PrincipalRefunded(bytes32 indexed messageId,address indexed refundRecipient,uint256 amount)",
]);

type Destination = { target: PublicClient; to: { dispatcher: Address } };

export async function readMessageResult(r: Destination, id: Hash, blockHash: Hash) {
  const [code, cutoff] = await r.target.readContract({
    address: r.to.dispatcher,
    abi: dispatchABI,
    functionName: "result",
    args: [id],
    blockHash,
    requireCanonical: true,
  });
  if (code > bridgeStatus.disabled || (code === bridgeStatus.cancelledByRetirement) !== cutoff > 0n)
    throw Error("unsupported message result");
  return { code: code as MessageStatus, cutoff };
}
export async function readMessageStatus(r: Destination, id: Hash, blockHash: Hash) {
  return (await readMessageResult(r, id, blockHash)).code;
}

export type DeliveryState = {
  blockHash: Hash;
  status: MessageStatus;
  cutoff: bigint;
  waiting?: "disabled" | "paused" | "target" | "unprepared";
  retirement?: boolean;
};
export async function deliveryState(r: Destination, m: WalletMessage): Promise<DeliveryState> {
  const { hash: blockHash } = await r.target.getBlock();
  const dispatcher = {
    address: r.to.dispatcher,
    abi: dispatchABI,
    blockHash,
    requireCanonical: true,
  } as const;
  const { code: status, cutoff } = await readMessageResult(r, m.messageID, blockHash);
  const state = { status, cutoff, blockHash };
  if (
    (status === bridgeStatus.cancelledByRecipient ||
      status === bridgeStatus.cancelledByRetirement) &&
    (m.kind !== "asset" ||
      (status === bridgeStatus.cancelledByRetirement && m.sourceNonce >= cutoff))
  )
    throw Error("invalid cancellation result");
  if (isTerminal(status)) return state;
  if (m.kind === "asset") {
    const [route, boundary] = await r.target.readContract({
      ...dispatcher,
      functionName: "receiveRoute",
      args: [m.sourceDomain, m.asset.mappingCommitment],
    });
    if (route === 0) return { ...state, waiting: "unprepared" };
    if (route === 2 && m.sourceNonce < boundary)
      return { ...state, retirement: true, cutoff: boundary };
    if (route !== 1 || boundary !== 0n) throw Error("invalid retirement boundary");
  }
  if (status === bridgeStatus.disabled) return { ...state, waiting: "disabled" };
  if (await r.target.readContract({ ...dispatcher, functionName: "paused" }))
    return { ...state, waiting: "paused" };
  if (
    m.kind === "generic" &&
    !(await r.target.readContract({
      ...dispatcher,
      functionName: "isExecutableTarget",
      args: [m.generic.target],
    }))
  )
    return { ...state, waiting: "target" };
  return state;
}

/** Only matching logs emitted by the actual Dispatcher can attribute this transaction. */
export function transactionEffect(
  receipt: Pick<TransactionReceipt, "status" | "logs">,
  dispatcher: Address,
  m: WalletMessage,
) {
  if (receipt.status !== "success") return "reverted";
  for (const log of receipt.logs) {
    if (!isAddressEqual(log.address, dispatcher) || log.topics[1] !== m.messageID) continue;
    if (
      !dispatchABI.some(
        (event) => event.type === "event" && toEventSelector(event) === log.topics[0],
      )
    )
      continue;
    const event = decodeEventLog({ abi: dispatchABI, topics: log.topics, data: log.data });
    if (event.eventName === "MessageExecuted") return "executed";
    if (m.kind !== "asset") throw Error("unexpected asset event");
    if (event.eventName === "AssetCancelled") {
      if (event.args.reason === bridgeStatus.cancelledByRecipient && !event.args.cutoff)
        return "cancelledByRecipient";
      if (
        event.args.reason === bridgeStatus.cancelledByRetirement &&
        m.sourceNonce < event.args.cutoff
      )
        return "cancelledByRetirement";
      throw Error("incorrect cancellation event");
    }
    if (
      isAddressEqual(event.args.refundRecipient, m.asset.refundRecipient) &&
      event.args.amount === m.asset.amount
    )
      return "refunded";
    throw Error("incorrect principal refund event");
  }
  return "skipped";
}

export type AttemptReference = {
  hash: Hash;
  action: "execute" | "cancel" | "refund";
  sender: Address;
  blockHash?: Hash;
  blockNumber?: string;
};
export type MessageAttempt = AttemptReference & {
  status: "pending" | "reverted" | "included" | "replaced" | "missing" | "unknown";
  effect?: ReturnType<typeof transactionEffect>;
  blockResult?: MessageStatus;
  blockDebit?: number;
};

/** Recheck the saved transaction at its canonical block. Neither an included
 * transaction nor the end-of-block result identifies the caller that delivered it.
 */
export async function observeAttempt(
  client: PublicClient,
  dispatcher: Address,
  outbox: Address,
  message: WalletMessage | undefined,
  { hash, action, sender, blockHash, blockNumber }: AttemptReference,
): Promise<MessageAttempt> {
  const record: MessageAttempt = {
    hash,
    action,
    sender,
    blockHash,
    blockNumber,
    status: "unknown",
  };
  try {
    const receipt = await client.getTransactionReceipt({ hash });
    const canonical = await client.getBlock({ blockNumber: receipt.blockNumber });
    if (canonical.hash !== receipt.blockHash) return { ...record, status: "replaced" };
    if (receipt.transactionHash !== hash || !isAddressEqual(receipt.from, sender)) return record;
    record.blockNumber = String(receipt.blockNumber);
    record.blockHash = receipt.blockHash;
    if (message) {
      record.effect = transactionEffect(receipt, dispatcher, message);
      if (action === "refund")
        record.blockDebit = await client
          .readContract({
            address: outbox,
            abi: outboxABI,
            functionName: "debit",
            args: [message.messageID],
            blockHash: receipt.blockHash,
            requireCanonical: true,
          })
          .catch(() => undefined);
      else
        record.blockResult = await readMessageStatus(
          { target: client, to: { dispatcher } },
          message.messageID,
          receipt.blockHash,
        ).catch(() => undefined);
    }
    record.status = receipt.status === "success" ? "included" : "reverted";
  } catch (error) {
    // A wallet may supply a client built from a separate viem installation.
    if (error instanceof Error && error.name === "TransactionReceiptNotFoundError") {
      try {
        const tx = await client.getTransaction({ hash });
        if (!tx.blockHash) record.status = "pending";
      } catch (e) {
        if (e instanceof Error && e.name === "TransactionNotFoundError")
          record.status = blockHash ? "replaced" : "missing";
      }
    }
  }
  return record;
}
