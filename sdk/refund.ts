import {
  encodeAbiParameters,
  encodeFunctionData,
  isAddressEqual,
  parseAbi,
  parseAbiParameters,
  type Address,
  type Hash,
  type Hex,
  type PublicClient,
} from "viem";
import { bridgeStatus, messageStatusSlot } from "./bridge.ts";
import { settlementRecord } from "./static-execution.ts";
import {
  messageAppended,
  readMessageResult,
  parseAppendedMessage,
  parseWalletMessage,
  outboxABI,
  type WalletMessage,
  type BridgeTx,
  type Direction,
} from "./wallet.ts";

export const originABI = parseAbi([
  "struct Origin {uint64 blockNumber; uint64 timestamp; bytes32 blockHash; bytes32 stateRoot; bytes32 ethereumNetworkIdentity; bytes32 authenticationVersion;}",
  "function latest() view returns (Origin)",
  "function identity(Origin o) pure returns (bytes32)",
  "function getOrigin(bytes32 id) view returns (Origin)",
]);
const common = [
  "struct Asset { bytes32 mappingCommitment; uint256 amount; address recipient; address refundRecipient; }",
  "struct Opening { bytes[] account; bytes[] value; }",
] as const;
export const ethereumRefund = parseAbi([
  ...common,
  "function refundAsset(uint64 nonce,address sender,Asset asset,uint64 height,bytes32 acceptedID,Opening opening)",
]);
export const metisRefund = parseAbi([
  ...common,
  "function refundAsset(uint64 nonce,address sender,Asset asset,bytes32 originID,Opening opening)",
]);
export const latestHeight = parseAbi(["function latestAcceptedHeight() view returns (uint64)"]);

const pageSize = 1024n;

// Walk back to the deployment boundary. RPC failures must remain distinguishable from absence.
function* blockPages(from: bigint, to: bigint) {
  for (let end = to; end >= from;) {
    const start = end - from >= pageSize ? end - pageSize + 1n : from;
    yield { fromBlock: start, toBlock: end };
    end = start - 1n;
  }
}

export type RefundRoute = {
  source: PublicClient;
  target: PublicClient;
  direction: Direction;
  sourceOutbox: Address;
  sourceDomain: Hash;
  sourceDispatcher: Address;
  targetDispatcher: Address;
  settlement: Address;
  l1Origin: Address;
  sourceFromBlock: bigint;
  original?: WalletMessage;
};
export type RefundAnchor = { height: bigint; acceptedID: Hash } | { originID: Hash };
export type RefundCandidate = {
  messageID: Hash;
  dispatcher: Address;
  targetNumber: string | number;
  sourceNonce: number | string;
  eventData: Hex;
  envelope: Hex;
};
export type RefundPlan =
  | { status: "paid" | "pending-anchor" | "no-cancellation-at-anchor"; messageID: Hash }
  | {
      status: "eligible";
      messageID: Hash;
      transaction: BridgeTx;
      anchor: RefundAnchor;
      recipient: Address;
      amount: bigint;
    };

/** The source dispatcher authenticates the remote historical opening, original message and source debit in a pinned call. */
export async function prepareRefund(
  route: RefundRoute,
  messageID: Hash,
  requested?: RefundAnchor,
  indexedCandidate?: () => Promise<RefundCandidate>,
): Promise<RefundPlan> {
  const { source, target, sourceDispatcher, targetDispatcher } = route;
  const inbound = route.direction === "e2m";
  if (requested && inbound !== "acceptedID" in requested)
    throw Error("refund anchor direction mismatch");
  const head = await source.getBlock();
  const fixed = { blockHash: head.hash, requireCanonical: true } as const;
  const debit = await source.readContract({
    ...fixed,
    address: route.sourceOutbox,
    abi: outboxABI,
    functionName: "debit",
    args: [messageID],
  });
  if (debit === 2) return { status: "paid", messageID };
  if (debit !== 1) throw Error("source debit not recorded");

  let anchor: RefundAnchor, hash: Hash, stateRoot: Hash;
  if (inbound) {
    const selected = requested && "acceptedID" in requested ? requested : undefined;
    const height =
      selected?.height ??
      (await source.readContract({
        ...fixed,
        address: route.settlement,
        abi: latestHeight,
        functionName: "latestAcceptedHeight",
      }));
    if (!height) return { status: "pending-anchor", messageID };
    const [record, acceptedID] = await source.readContract({
      address: route.settlement,
      abi: settlementRecord,
      functionName: "readAcceptedRecord",
      args: [height],
      ...fixed,
    });
    if (
      (selected && acceptedID !== selected.acceptedID) ||
      record.postAnchor.consensusHeight !== height
    )
      throw Error("Accepted record differs from refund anchor");
    anchor = { height, acceptedID };
    hash = record.postAnchor.executionBlockHash;
    stateRoot = record.postAnchor.executionStateRoot;
  } else {
    const at = { address: route.l1Origin, abi: originABI, ...fixed };
    const originID =
      requested && "originID" in requested
        ? requested.originID
        : await source.readContract({
            ...at,
            functionName: "identity",
            args: [await source.readContract({ ...at, functionName: "latest" })],
          });
    const origin = await source.readContract({
      ...at,
      functionName: "getOrigin",
      args: [originID],
    });
    anchor = { originID };
    hash = origin.blockHash;
    stateRoot = origin.stateRoot;
  }
  const historical = await target.getBlock({ blockHash: hash });
  if (historical.hash !== hash || historical.stateRoot !== stateRoot)
    throw Error("destination block differs from authenticated anchor");
  const result = await readMessageResult(
    { target, to: { dispatcher: targetDispatcher } },
    messageID,
    hash,
  );
  if (
    result.code !== bridgeStatus.cancelledByRecipient &&
    result.code !== bridgeStatus.cancelledByRetirement
  )
    return { status: "no-cancellation-at-anchor", messageID };
  const context = { domain: route.sourceDomain, direction: route.direction };
  let message: WalletMessage | undefined;
  if (indexedCandidate) {
    const c = await indexedCandidate();
    if (
      c.messageID !== messageID ||
      !isAddressEqual(c.dispatcher, targetDispatcher) ||
      BigInt(c.targetNumber) > historical.number ||
      c.eventData !==
        encodeAbiParameters(parseAbiParameters("uint8,uint64"), [result.code, result.cutoff])
    )
      throw Error("refund index differs from anchored cancellation");
    message = parseWalletMessage(c.envelope, { ...context, nonce: BigInt(c.sourceNonce) });
  } else if (route.original) {
    message = parseWalletMessage(route.original.envelope, {
      ...context,
      nonce: route.original.sourceNonce,
    });
  } else {
    for (const page of blockPages(route.sourceFromBlock, head.number)) {
      const logs = await source.getLogs({
        address: route.sourceOutbox,
        event: messageAppended,
        args: { messageID },
        strict: true,
        ...page,
      });
      if (logs.length > 1) throw Error("duplicate original messages");
      if (logs.length) {
        message = parseAppendedMessage(logs[0].args, context);
        break;
      }
    }
  }
  if (!message || message.kind !== "asset" || message.messageID !== messageID)
    throw Error("missing or inconsistent original asset");
  const { sourceNonce, sourceSender, asset } = message;
  if (result.code === bridgeStatus.cancelledByRetirement) {
    const [status, cutoff] = await source.readContract({
      ...fixed,
      address: route.sourceOutbox,
      abi: outboxABI,
      functionName: "sendRoute",
      args: [route.sourceDomain, asset.mappingCommitment],
    });
    if (status !== 2 || cutoff !== result.cutoff || sourceNonce >= cutoff)
      throw Error("retirement boundary mismatch");
  }
  const key = messageStatusSlot(messageID);
  const { accountProof, storageProof } = await target.getProof({
    address: targetDispatcher,
    blockHash: hash,
    requireCanonical: true,
    storageKeys: [key],
  });
  if (
    storageProof.length !== 1 ||
    BigInt(storageProof[0].key) !== BigInt(key) ||
    !accountProof.length ||
    !storageProof[0].proof.length ||
    storageProof[0].value !== (BigInt(result.code) | (result.cutoff << 8n))
  )
    throw Error("missing or inconsistent result opening");
  const opening = { account: accountProof, value: storageProof[0].proof };
  const data =
    "acceptedID" in anchor
      ? encodeFunctionData({
          abi: ethereumRefund,
          functionName: "refundAsset",
          args: [sourceNonce, sourceSender, asset, anchor.height, anchor.acceptedID, opening],
        })
      : encodeFunctionData({
          abi: metisRefund,
          functionName: "refundAsset",
          args: [sourceNonce, sourceSender, asset, anchor.originID, opening],
        });
  await source.call({ to: sourceDispatcher, data, ...fixed });
  return {
    status: "eligible",
    messageID,
    anchor,
    recipient: asset.refundRecipient,
    amount: asset.amount,
    transaction: { to: sourceDispatcher, value: 0n, data },
  };
}
