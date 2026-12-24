import {
  concatHex,
  encodeAbiParameters,
  isAddressEqual,
  keccak256,
  parseAbi,
  parseAbiParameters,
  zeroHash,
  type Address,
  type Hash,
  type Hex,
  type PublicClient,
} from "viem";
import {
  bridgeStatus,
  bridgeTreeSlot,
  bridgeVersionV1,
  isTerminal,
  validateRootIdentity,
} from "./bridge.ts";
import { tileProof, verifyProof } from "./imt.ts";
import { storageTail, outboxRootSlot, verifyOutboxOpening } from "./outbox-opening.ts";
import { originABI, latestHeight, prepareRefund } from "./refund.ts";
import {
  bridgeTreeID,
  checkRoute,
  contracts,
  discoverStaticExecution,
  settlementRecord,
  asEnvelope,
  encodeAcceptedOpening,
  encodeDelivery,
  type StaticExecutionRoute,
} from "./static-execution.ts";
import {
  deliveryState,
  observeAttempt,
  type AttemptReference,
  readMessageResult,
  messageAppended,
  outboxABI,
  parseAppendedMessage,
  type Direction,
  type WalletMessage,
  type BridgeTx,
} from "./wallet.ts";

const historical = parseAbi([
  "function checkpoint() view returns (bytes32,uint64,uint64)",
  "function sealedRoot(uint64 epoch) view returns (bytes32)",
  "function hub() view returns (address)",
  "function hubCodeHash() view returns (bytes32)",
  "function outbox() view returns (address)",
  "function outboxCodeHash() view returns (bytes32)",
]);

export type HistoryRoute = {
  source: PublicClient;
  target: PublicClient;
  direction: Direction;
  domain: Hash;
  capacity: bigint;
  fromBlock: bigint;
  outbox: Address;
  dispatcher: Address;
  settlement: Address;
  l1Origin: Address;
  static?: { mirrors: URL[]; route: StaticExecutionRoute };
};
export type HistoricalAnchor =
  | { height: bigint; acceptedID: Hash }
  | { originID: Hash }
  | { cachedBlockHash: Hash };
type Options = {
  account?: Address;
  anchor?: HistoricalAnchor;
  gasFloor?: bigint;
  requireAll?: boolean;
};

async function historicalHead(r: HistoryRoute, blockHash: Hash, selected?: HistoricalAnchor) {
  const fixed = { blockHash, requireCanonical: true } as const;
  if (selected && "cachedBlockHash" in selected) return { hash: selected.cachedBlockHash };
  if (r.direction === "e2m") {
    if (selected && !("originID" in selected)) throw Error("expected Applied origin");
    const origin = { ...fixed, address: r.l1Origin, abi: originABI };
    const originID =
      selected?.originID ??
      (await r.target.readContract({
        ...origin,
        functionName: "identity",
        args: [await r.target.readContract({ ...origin, functionName: "latest" })],
      }));
    const o = await r.target.readContract({
      ...origin,
      functionName: "getOrigin",
      args: [originID],
    });
    return { hash: o.blockHash, state: o.stateRoot, originID };
  }
  if (selected && !("acceptedID" in selected)) throw Error("expected Accepted record");
  const height =
    selected?.height ??
    (await r.target.readContract({
      ...fixed,
      address: r.settlement,
      abi: latestHeight,
      functionName: "latestAcceptedHeight",
    }));
  if (!height) throw Error("awaiting Accepted checkpoint");
  const [record, acceptedID] = await r.target.readContract({
    ...fixed,
    address: r.settlement,
    abi: settlementRecord,
    functionName: "readAcceptedRecord",
    args: [height],
  });
  const post = record.postAnchor;
  if (
    !post.outbox.present ||
    post.consensusHeight !== height ||
    post.outbox.identity !== r.domain ||
    acceptedID === zeroHash ||
    (selected && selected.acceptedID !== acceptedID)
  )
    throw Error("Accepted checkpoint mismatch");
  return {
    hash: post.executionBlockHash,
    state: post.executionStateRoot,
    height,
    acceptedID,
    checkpoint: post.outbox,
  };
}

// Only complete subtrees go into tiles. A partial right edge is folded by tileProof.
function membership(ids: Hash[], index: bigint, root: Hash) {
  const rows = [ids];
  let row = ids;
  for (let level = 1; row.length >= 2; level++) {
    row = Array.from({ length: Math.floor(row.length / 2) }, (_, i) =>
      keccak256(concatHex([row[2 * i], row[2 * i + 1]])),
    );
    if (level % 8 === 0) rows.push(row);
  }
  const count = BigInt(ids.length);
  const aux = tileProof(count, index, (level, tile) =>
    rows[level / 8].slice(Number(tile) * 256, (Number(tile) + 1) * 256),
  );
  if (!verifyProof(root, ids[Number(index)], count, index, aux))
    throw Error("source messages do not open historical root");
  return aux;
}

async function history(
  r: HistoryRoute,
  nonce: bigint,
  targetHash: Hash,
  options: Options,
  cancel: boolean,
  expected?: Hash,
) {
  if (r.direction === "m2e" && r.static) {
    const { route } = r.static;
    if (
      !isAddressEqual(route.dispatcher, r.dispatcher) ||
      !isAddressEqual(route.settlement, r.settlement)
    )
      throw Error("inconsistent wallet deployment");
    const [chainId, genesis] = await Promise.all([
      r.target.getChainId(),
      r.target.getBlock({ blockNumber: 0n }),
    ]);
    if (chainId !== route.chainId || genesis.hash !== route.genesisHash)
      throw Error("invalid target chain");
    await checkRoute(r.target, route, targetHash);
  }
  const head = await historicalHead(r, targetHash, options.anchor);
  const block = await r.source.getBlock({ blockHash: head.hash });
  if (block.hash !== head.hash || (head.state && block.stateRoot !== head.state))
    throw Error("unverified source block");
  const fixed = { blockHash: head.hash, requireCanonical: true } as const;
  const source = { ...fixed, address: r.outbox, abi: historical };
  const [current, count, k] = await r.source.readContract({
    ...source,
    functionName: "checkpoint",
  });
  if (r.capacity !== k || k < 1n || k > 1n << 32n || nonce < 0n || nonce >= count)
    throw Error("message outside checkpoint");
  if (head.checkpoint && (head.checkpoint.count !== count || head.checkpoint.root !== current))
    throw Error("source differs from Accepted checkpoint");
  const epoch = nonce / k,
    start = epoch * k,
    sealed = epoch < (count - 1n) / k;
  const n = sealed ? k : count - start;
  const root = sealed
    ? await r.source.readContract({ ...source, functionName: "sealedRoot", args: [epoch] })
    : current;
  const identity = {
    sourceDomain: r.domain,
    epochCapacity: k,
    epoch,
    epochStartNonce: start,
    epochCount: n,
    rootGlobalCount: start + n,
    root,
    bridgeVersion: bridgeVersionV1,
  };
  validateRootIdentity(identity);
  const target = { blockHash: targetHash, requireCanonical: true, address: r.dispatcher } as const;
  const digest = await r.target.readContract({
    ...target,
    abi: contracts,
    functionName: "authenticatedRoots",
    args: [start + n, root],
  });
  let rootProof: Hex = "0x";
  if (digest === zeroHash) {
    if (!head.state) throw Error("selected historical root is not cached");
    let account: readonly Hex[] = [],
      header: readonly Hex[] = [],
      tail: readonly Hex[] = [];
    if (sealed || head.originID) {
      const inbound = r.direction === "e2m";
      const [approved, code] = await Promise.all([
        r.target.readContract({
          ...target,
          abi: historical,
          functionName: inbound ? "hub" : "outbox",
        }),
        r.target.readContract({
          ...target,
          abi: historical,
          functionName: inbound ? "hubCodeHash" : "outboxCodeHash",
        }),
      ]);
      if (!isAddressEqual(approved, r.outbox)) throw Error("unapproved historical outbox");
      const keys = [bridgeTreeSlot(r.domain), outboxRootSlot(r.domain, epoch)];
      const proof = await r.source.getProof({ ...fixed, address: r.outbox, storageKeys: keys });
      const [a, b] = proof.storageProof;
      if (
        proof.storageProof.length !== 2 ||
        BigInt(a.key) !== BigInt(keys[0]) ||
        BigInt(b.key) !== BigInt(keys[1])
      )
        throw Error("wrong historical storage openings");
      account = proof.accountProof;
      header = a.proof;
      tail = storageTail(header, b.proof);
      await verifyOutboxOpening(head.state, r.outbox, code, identity, account, header, tail);
    }
    rootProof = head.originID
      ? encodeAbiParameters(parseAbiParameters("bytes32,bytes[],bytes[],bytes[]"), [
          head.originID,
          account,
          header,
          tail,
        ])
      : encodeAcceptedOpening({
          height: head.height!,
          acceptedID: head.acceptedID!,
          outboxAccount: account,
          tree: { count: header, root: tail },
        });
  }
  let message: WalletMessage | undefined;
  const ids: Hash[] = [];
  for (let from = r.fromBlock; from <= block.number; from += 1024n) {
    const logs = await r.source.getLogs({
      address: r.outbox,
      event: messageAppended,
      strict: true,
      fromBlock: from,
      toBlock: from + 1023n < block.number ? from + 1023n : block.number,
    });
    for (const log of logs) {
      const i = log.args.nonce;
      if (i < start || i >= start + n) continue;
      if (!isAddressEqual(log.address, r.outbox) || log.removed || i !== start + BigInt(ids.length))
        throw Error("inconsistent source log order");
      const m = parseAppendedMessage(log.args, r);
      if (i === nonce) message = m;
      ids.push(m.messageID);
    }
  }
  if (!message || BigInt(ids.length) !== n || (expected && expected !== message.messageID))
    throw Error("incomplete or inconsistent source history");
  const auxiliaryHashes = membership(ids, nonce - start, root);
  const range = {
    rootCount: start + n,
    rootProof,
    startNonce: nonce,
    messages: [asEnvelope(message.envelope)],
    auxiliaryHashes,
  };
  const data = encodeDelivery(range, { ...options, cancel });
  const tx = { to: r.dispatcher, value: 0n, data };
  await r.target.call({
    ...tx,
    account: options.account,
    blockHash: targetHash,
    requireCanonical: true,
  });
  return { transaction: tx, message, identity };
}

export async function prepareFromHistory(
  route: HistoryRoute,
  nonce: bigint,
  options: Options & {
    cancel?: boolean;
    expectedMessageID?: Hash;
    /** Rehearse against this canonical destination block instead of the current head. */
    targetBlockHash?: Hash;
  } = {},
) {
  return history(
    route,
    nonce,
    options.targetBlockHash ?? (await route.target.getBlock()).hash,
    options,
    !!options.cancel,
    options.expectedMessageID,
  );
}

async function prepare(
  r: HistoryRoute,
  m: WalletMessage,
  opts: Options,
  cancel: boolean,
): Promise<BridgeTx> {
  if (m.sourceDomain !== r.domain) throw Error("unapproved source domain");
  if (
    r.direction === "m2e" &&
    r.static &&
    (!isAddressEqual(r.static.route.dispatcher, r.dispatcher) ||
      !isAddressEqual(r.static.route.settlement, r.settlement))
  )
    throw Error("inconsistent wallet deployment");
  const state = await deliveryState({ target: r.target, to: { dispatcher: r.dispatcher } }, m);
  if (isTerminal(state.status)) throw Error("message already terminal");
  if (cancel) {
    if (
      m.kind !== "asset" ||
      state.waiting === "unprepared" ||
      (!state.retirement && (!opts.account || !isAddressEqual(opts.account, m.asset.recipient)))
    )
      throw Error("only the recipient can cancel before retirement");
  } else {
    if (state.retirement) throw Error("retired asset requires cancellation");
    if (state.waiting) throw Error("delivery waiting: " + state.waiting);
  }
  const options = { ...opts, cancel, requireAll: opts.requireAll ?? true };
  if (r.direction === "m2e" && r.static && !opts.anchor) {
    const tree = bridgeTreeID({
      sourceDomain: r.domain,
      bridgeVersion: 1,
      epochCapacity: r.capacity,
    });
    for (const origin of r.static.mirrors) {
      try {
        const plan = await discoverStaticExecution(
          origin,
          r.target,
          r.static.route,
          {
            ...options,
            tree,
            nonce: m.sourceNonce,
            epoch: m.sourceNonce / r.capacity,
            expectedMessageID: m.messageID,
          },
          undefined,
          { hash: state.blockHash },
        );
        return plan.transactions[0];
      } catch {
        /* An authenticated source reconstruction remains possible. */
      }
    }
  }
  return (await history(r, m.sourceNonce, state.blockHash, options, cancel, m.messageID))
    .transaction;
}

export function prepareExecution(
  route: HistoryRoute,
  message: WalletMessage,
  options: Options = {},
) {
  return prepare(route, message, options, false);
}
export function prepareCancellation(
  route: HistoryRoute,
  message: WalletMessage,
  options: { account: Address; anchor?: HistoricalAnchor },
) {
  return prepare(route, message, options, true);
}

export async function messageView(
  r: HistoryRoute & { sourceDispatcher: Address },
  message: WalletMessage,
  context: {
    account?: Address;
    attempts?: readonly AttemptReference[];
  } = {},
) {
  if (message.sourceDomain !== r.domain) throw Error("unapproved source domain");
  const state = await deliveryState(
    { target: r.target, to: { dispatcher: r.dispatcher } },
    message,
  );
  const result = { code: state.status, cutoff: state.retirement ? 0n : state.cutoff };
  const availableActions: ("execute" | "cancel" | "refund")[] = [],
    waitingReasons: string[] = [];
  let debit: number | undefined;
  if (message.kind === "asset") {
    const hash = (await r.source.getBlock()).hash;
    debit = await r.source.readContract({
      address: r.outbox,
      abi: outboxABI,
      functionName: "debit",
      args: [message.messageID],
      blockHash: hash,
      requireCanonical: true,
    });
    const cancelled =
      result.code === bridgeStatus.cancelledByRecipient ||
      result.code === bridgeStatus.cancelledByRetirement;
    if (debit !== 1 && !(cancelled && debit === 2))
      throw Error("inconsistent source debit and result");
    if (cancelled && debit === 1) {
      const plan = await prepareRefund(
        {
          source: r.source,
          target: r.target,
          direction: r.direction,
          sourceDomain: r.domain,
          sourceOutbox: r.outbox,
          sourceDispatcher: r.sourceDispatcher,
          targetDispatcher: r.dispatcher,
          settlement: r.settlement,
          l1Origin: r.l1Origin,
          sourceFromBlock: r.fromBlock,
          original: message,
        },
        message.messageID,
      );
      if (plan.status === "eligible") availableActions.push("refund");
      else if (plan.status === "paid") debit = 2;
      else waitingReasons.push("refund-proof");
    }
    if (
      !isTerminal(result.code) &&
      state.waiting !== "unprepared" &&
      (state.retirement ||
        (context.account && isAddressEqual(context.account, message.asset.recipient)))
    )
      availableActions.push("cancel");
  }
  if (state.waiting) waitingReasons.push(state.waiting);
  else if (!isTerminal(result.code) && !state.retirement) availableActions.push("execute");
  const attempts = await Promise.all(
    (context.attempts ?? []).map((attempt) => {
      const refund = attempt.action === "refund";
      return observeAttempt(
        refund ? r.source : r.target,
        refund ? r.sourceDispatcher : r.dispatcher,
        r.outbox,
        message,
        attempt,
      );
    }),
  );
  const confirmation = async () => {
    if (!isTerminal(result.code)) return;
    const source = debit === 2;
    const client = source ? r.source : r.target;
    const { hash } = await client.getBlock({ blockTag: "finalized" });
    if (source) {
      const recorded = await r.source.readContract({
        address: r.outbox,
        abi: outboxABI,
        functionName: "debit",
        args: [message.messageID],
        blockHash: hash,
        requireCanonical: true,
      });
      if (recorded === 2) return { chain: "source" as const, blockHash: hash };
    } else {
      const at = await readMessageResult(
        { target: r.target, to: { dispatcher: r.dispatcher } },
        message.messageID,
        hash,
      );
      if (at.code === result.code && at.cutoff === result.cutoff)
        return { chain: "target" as const, blockHash: hash };
    }
  };
  return {
    message,
    result,
    debit,
    availableActions,
    waitingReasons,
    attempts,
    confirmation: await confirmation().catch(() => undefined),
  };
}
