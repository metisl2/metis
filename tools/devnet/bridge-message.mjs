// Resolve an operator's message ID from the approved Outboxes and current contract state.
import { isHash, parseAbi } from "viem";
import { deliveryState, messageAppended, parseBridgeReceipt } from "@metisl2/sdk/wallet";
import { bridgeStatus, isTerminal } from "@metisl2/sdk/bridge";
import { prepareRefund } from "@metisl2/sdk/refund";
import { bridgeTreeID, discoverStaticExecution } from "@metisl2/sdk/static-execution";

const contracts = parseAbi([
  "function latest() view returns ((uint64 blockNumber,uint64 timestamp,bytes32 blockHash,bytes32 stateRoot,bytes32 ethereumNetworkIdentity,bytes32 authenticationVersion))",
]);

export function executionSummary(logs) {
  const status = (log) => {
    if (log.eventName === "MessageExecuted") return bridgeStatus.succeeded;
    if (
      log.eventName !== "AssetCancelled" ||
      ![bridgeStatus.cancelledByRecipient, bridgeStatus.cancelledByRetirement].includes(
        log.args.reason,
      )
    )
      throw Error("Unexpected Dispatcher event");
    return log.args.reason;
  };
  const succeeded = logs.filter((l) => status(l) === bridgeStatus.succeeded).length;
  const last = logs.at(-1);
  return {
    succeeded,
    cancelled: logs.length - succeeded,
    lastMessage: last?.args.messageId,
    lastStatus: last && status(last),
    transaction: last?.transactionHash,
  };
}

export async function messageStatus(id, pair, l1, l2, acceptedExecution) {
  if (!isHash(id)) throw Error("MESSAGE_ID must be a 32-byte hex hash");
  for (const direction of ["e2m", "m2e"]) {
    const inbound = direction === "e2m";
    const [source, target, from, to] = inbound
      ? [l1, l2, pair.l1, pair.l2]
      : [l2, l1, pair.l2, pair.l1];
    const first = BigInt(from.fromBlock);
    let log;
    for (let end = await source.getBlockNumber(); end >= first;) {
      const start = end - first >= 1023n ? end - 1023n : first;
      [log] = await source.getLogs({
        address: from.outbox,
        event: messageAppended,
        args: { messageID: id },
        fromBlock: start,
        toBlock: end,
        strict: true,
      });
      if (log) break;
      end = start - 1n;
    }
    if (!log) continue;
    const receipt = await source.getTransactionReceipt({ hash: log.transactionHash });
    const m = parseBridgeReceipt(receipt, from.outbox, {
      direction,
      domain: from.instance.domain,
    }).find((item) => item.messageID.toLowerCase() === id.toLowerCase());
    const instance = from.instance;
    if (instance.domain !== m?.sourceDomain)
      throw Error("Message does not belong to the approved source instance");
    const { status, waiting, blockHash, retirement } = await deliveryState({ target, to }, m);
    const result = {
      direction,
      messageID: m.messageID,
      sourceTransaction: log.transactionHash,
      sourceBlock: log.blockNumber,
      sourceNonce: m.sourceNonce,
      status,
      targetBlock: blockHash,
      retirement,
    };
    if (status === bridgeStatus.succeeded) return { ...result, stage: "succeeded" };
    if (isTerminal(status)) {
      if (m.kind !== "asset") throw Error("Generic cannot be cancelled");

      const refund = await prepareRefund(
        {
          source,
          target,
          direction,
          sourceDispatcher: from.dispatcher,
          targetDispatcher: to.dispatcher,
          sourceDomain: from.instance.domain,
          sourceOutbox: from.outbox,
          settlement: pair.proof.settlement,
          l1Origin: pair.l1Origin,
          sourceFromBlock: BigInt(from.fromBlock),
          targetFromBlock: BigInt(to.fromBlock),
        },
        m.messageID,
      );
      const stage =
        refund.status === "paid"
          ? "refunded"
          : refund.status === "eligible"
            ? "ready-to-refund"
            : "waiting-for-refund-anchor";
      return { ...result, stage };
    }
    if (waiting)
      return {
        ...result,
        stage: {
          disabled: "message-disabled",
          unprepared: "waiting-for-receiving-route",
          paused: "delivery-paused",
          target: "waiting-for-target-code",
        }[waiting],
      };
    if (inbound) {
      const origin = await l2.readContract({
        address: pair.l1Origin,
        abi: contracts,
        functionName: "latest",
      });
      if (origin.blockNumber < log.blockNumber)
        return { ...result, stage: "waiting-for-l1-origin", installedOrigin: origin.blockNumber };
    }
    if (inbound)
      return { ...result, stage: retirement ? "waiting-for-retirement" : "waiting-for-executor" };
    if (acceptedExecution < log.blockNumber)
      return { ...result, stage: "waiting-for-settlement", acceptedExecution };
    const capacity = BigInt(instance.capacity);
    const tree = bridgeTreeID({
      sourceDomain: m.sourceDomain,

      epochCapacity: capacity,
      bridgeVersion: instance.bridgeVersion,
    });
    try {
      const plan = await discoverStaticExecution(
        new URL(pair.mirror),
        l1,
        {
          ...pair.proof,
          dispatcher: pair.l1.dispatcher,
          chainId: pair.l1.chainId,
          genesisHash: pair.l1.genesisHash,
        },
        {
          tree,
          nonce: m.sourceNonce,
          epoch: m.sourceNonce / capacity,
          expectedMessageID: m.messageID,
        },
      );
      return {
        ...result,
        stage: retirement ? "ready-to-retire" : "ready-to-execute",
        rootRef: plan.rootRef,
      };
    } catch (err) {
      return { ...result, stage: "waiting-for-usable-proof", reason: err.message };
    }
  }
  return { messageID: id, stage: "source-message-not-found" };
}
