import {
  decodeAbiParameters,
  encodeAbiParameters,
  encodeFunctionData,
  isAddressEqual,
  keccak256,
  parseAbi,
  parseAbiParameters,
  stringToHex,
  toHex,
  type Address,
  type Hash,
  type Hex,
  type PublicClient,
} from "viem";
import { settlementRecord } from "./static-execution.ts";
import { messageAppended, parseWalletMessage, type BridgeTx, type Direction } from "./wallet.ts";

const originABI = parseAbi([
  "struct Origin {uint64 blockNumber; uint64 timestamp; bytes32 blockHash; bytes32 stateRoot; bytes32 ethereumNetworkIdentity; bytes32 authenticationVersion;}",
  "function latest() view returns (Origin)",
  "function identity(Origin o) pure returns (bytes32)",
  "function getOrigin(bytes32 id) view returns (Origin)",
]);
const common = [
  "struct Entitlement {bytes32 sourceDomain; bytes32 messageID; bytes32 assetId; uint32 mappingVersion; uint256 amount; address refundRecipient; bytes32 sourceAssetCommitment; bytes32 retirementBoundaryID;}",
  "struct Proof {bytes[] terminal; bytes[] entitlement;}",
] as const;
const ethereumRefund = parseAbi([
  ...common,
  "function refund(bytes raw,Entitlement entitlement,uint64 height,bytes32 accepted,bytes[] receiverAccount,Proof proof)",
]);
const metisRefund = parseAbi([
  ...common,
  "struct ProxyProof {bytes[] proxyAccount; bytes[] implementationSlot; bytes[] implementationAccount;}",
  "function refund(bytes raw,Entitlement entitlement,bytes32 origin,ProxyProof receiverAccount,Proof proof)",
]);
const [entitlementEvent, refundPaid, isFinalized] = parseAbi([
  ...common,
  "event RefundEntitlementCreated(bytes32 indexed id,Entitlement entitlement)",
  "function refundPaid(bytes32 id) view returns (bool)",
  "function isAcceptedFinalized(bytes32 acceptedID) view returns (bool)",
]);
const postAnchor = settlementRecord[0].outputs[0].components[2];
const rangeAccepted = {
  type: "event",
  name: "RangeAccepted",
  inputs: [
    { type: "uint64", name: "start" },
    { type: "uint64", name: "end" },
    { type: "bytes32", name: "accepted", indexed: true },
    { type: "bytes32", name: "batchCommitment", indexed: true },
    { type: "bytes32[]", name: "batches" },
    { ...postAnchor, name: "parent" },
    { ...postAnchor, name: "post" },
  ],
} as const;
const implementationSlot = "0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc";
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
  sourceDispatcher: Address;
  targetDispatcher: Address;
  settlement: Address;
  finality: Address;
  l1Origin: Address;
  sourceFromBlock: bigint;
  targetFromBlock: bigint;
  settlementFromBlock?: bigint;
};
export type RefundAnchor = { height: bigint; acceptedID: Hash } | { originID: Hash };
export type RefundCandidate = {
  messageID: Hash;
  dispatcher: Address;
  targetNumber: string | number;
  eventData: Hex;
  envelope: Hex;
};
export type RefundPlan =
  | { status: "paid" | "pending-anchor" | "no-entitlement-at-anchor"; messageID: Hash }
  | {
      status: "eligible";
      messageID: Hash;
      transaction: BridgeTx;
      recipient: Address;
      amount: bigint;
    };

/** The source dispatcher authenticates the remote historical opening, original message and paid bit in a pinned call. */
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
  if (
    await source.readContract({
      address: sourceDispatcher,
      abi: [refundPaid],
      functionName: "refundPaid",
      args: [messageID],
      ...fixed,
    })
  )
    return { status: "paid", messageID };

  let anchor = requested;
  if (!anchor && inbound) {
    // The newest range is not necessarily finalized. Any finalized later state retains the entitlement.
    outer: for (const page of blockPages(
      route.settlementFromBlock ?? route.sourceFromBlock,
      head.number,
    )) {
      const ranges = await source.getLogs({
        address: route.settlement,
        event: rangeAccepted,
        ...page,
        strict: true,
      });
      for (const range of ranges.reverse()) {
        if (
          await source.readContract({
            address: route.finality,
            abi: [isFinalized],
            functionName: "isAcceptedFinalized",
            args: [range.args.accepted],
            ...fixed,
          })
        ) {
          anchor = { height: range.args.end, acceptedID: range.args.accepted };
          break outer;
        }
      }
    }
    if (!anchor) return { status: "pending-anchor", messageID };
  }
  if (!anchor) {
    const latest = await source.readContract({
      address: route.l1Origin,
      abi: originABI,
      functionName: "latest",
      ...fixed,
    });
    const originID = await source.readContract({
      address: route.l1Origin,
      abi: originABI,
      functionName: "identity",
      args: [latest],
      ...fixed,
    });
    anchor = { originID };
  }

  let hash: Hash, stateRoot: Hash;
  if ("acceptedID" in anchor) {
    if (
      requested &&
      !(await source.readContract({
        address: route.finality,
        abi: [isFinalized],
        functionName: "isAcceptedFinalized",
        args: [anchor.acceptedID],
        ...fixed,
      }))
    )
      throw Error("Accepted finality missing");
    const [record, id] = await source.readContract({
      address: route.settlement,
      abi: settlementRecord,
      functionName: "readAcceptedRecord",
      args: [anchor.height],
      ...fixed,
    });
    if (id !== anchor.acceptedID) throw Error("Accepted record differs from refund anchor");
    hash = record.postAnchor.executionBlockHash;
    stateRoot = record.postAnchor.executionStateRoot;
  } else {
    const origin = await source.readContract({
      address: route.l1Origin,
      abi: originABI,
      functionName: "getOrigin",
      args: [anchor.originID],
      ...fixed,
    });
    hash = origin.blockHash;
    stateRoot = origin.stateRoot;
  }
  const historical = await target.getBlock({ blockHash: hash });
  if (historical.hash !== hash || historical.stateRoot !== stateRoot)
    throw Error("destination block differs from authenticated anchor");
  let eventData: Hex | undefined, envelope: Hex | undefined;
  if (indexedCandidate) {
    const candidate = await indexedCandidate();
    if (
      candidate.messageID !== messageID ||
      !isAddressEqual(candidate.dispatcher, targetDispatcher)
    )
      throw Error("refund index candidate differs from requested message");
    if (BigInt(candidate.targetNumber) <= historical.number) {
      eventData = candidate.eventData;
      envelope = candidate.envelope;
    }
  } else {
    for (const page of blockPages(route.targetFromBlock, historical.number)) {
      const logs = await target.getLogs({
        address: targetDispatcher,
        event: entitlementEvent,
        args: { id: messageID },
        strict: true,
        ...page,
      });
      if (logs.length > 1) throw Error("duplicate refund entitlements");
      if (logs.length) {
        eventData = logs[0].data;
        break;
      }
    }
    if (eventData) {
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
          envelope = logs[0].args.envelope;
          break;
        }
      }
    }
  }
  if (!eventData) return { status: "no-entitlement-at-anchor", messageID };
  if (!envelope) throw Error("missing original Envelope");
  const message = parseWalletMessage(envelope);
  const [entitlement] = decodeAbiParameters([entitlementEvent.inputs[1]], eventData);
  if (
    message.kind !== "asset" ||
    entitlement.messageID !== messageID ||
    message.messageID !== messageID ||
    message.sourceDomain !== entitlement.sourceDomain ||
    message.asset.assetId !== entitlement.assetId ||
    message.asset.mappingVersion !== entitlement.mappingVersion ||
    message.asset.direction !== (inbound ? 0 : 1) ||
    message.asset.amount !== entitlement.amount ||
    !isAddressEqual(message.asset.refundRecipient, entitlement.refundRecipient)
  ) {
    throw Error("refund entitlement differs from original Envelope");
  }
  const [terminalSlot, entitlementSlot] = ["MESSAGE_OUTCOME_SLOT", "REFUND_ENTITLEMENT_SLOT"].map(
    (name) =>
      keccak256(
        encodeAbiParameters(parseAbiParameters("bytes32,bytes32"), [
          keccak256(stringToHex("METIS_" + name + "_V1")),
          messageID,
        ]),
      ),
  );
  const proof = await target.getProof({
    address: targetDispatcher,
    blockHash: hash,
    requireCanonical: true,
    storageKeys: inbound
      ? [terminalSlot, entitlementSlot]
      : [implementationSlot, terminalSlot, entitlementSlot],
  });
  const slot = (key: Hash) => {
    const result = proof.storageProof.find((x) => BigInt(x.key) === BigInt(key));
    if (!result) throw Error("missing refund storage opening");
    return result;
  };
  const slots = { terminal: slot(terminalSlot).proof, entitlement: slot(entitlementSlot).proof };
  let data: Hex;
  if ("acceptedID" in anchor) {
    data = encodeFunctionData({
      abi: ethereumRefund,
      functionName: "refund",
      args: [envelope, entitlement, anchor.height, anchor.acceptedID, proof.accountProof, slots],
    });
  } else {
    const impl = slot(implementationSlot);
    const implementation = await target.getProof({
      address: toHex(impl.value, { size: 20 }),
      storageKeys: [],
      blockHash: hash,
      requireCanonical: true,
    });
    data = encodeFunctionData({
      abi: metisRefund,
      functionName: "refund",
      args: [
        envelope,
        entitlement,
        anchor.originID,
        {
          proxyAccount: proof.accountProof,
          implementationSlot: impl.proof,
          implementationAccount: implementation.accountProof,
        },
        slots,
      ],
    });
  }
  await source.call({ to: sourceDispatcher, data, ...fixed });
  return {
    status: "eligible",
    messageID,
    recipient: entitlement.refundRecipient,
    amount: entitlement.amount,
    transaction: { to: sourceDispatcher, value: 0n, data },
  };
}
