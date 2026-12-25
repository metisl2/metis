import {
  decodeAbiParameters,
  encodeAbiParameters,
  encodeFunctionData,
  isHash,
  keccak256,
  parseAbi,
  parseAbiParameters,
  stringToHex,
  toHex,
  zeroHash,
  type Address,
  type Hash,
  type Hex,
  type PublicClient,
} from "viem";
import {
  bridgeVersionV1,
  bridgeEnvelope,
  bridgeMessageID,
  bridgeRootIdentityID,
  type RootIdentity,
} from "./bridge.ts";
import { parseWalletMessage } from "./wallet.ts";
import { verifyOutboxOpening } from "./outbox-opening.ts";
import { StaticReader } from "./static-reader.ts";
import { staticRangeProof, tileFormatV1 } from "./imt.ts";

const tag = (name: string) => keccak256(stringToHex("METIS_" + name + "_V1"));
const tagged = (name: string, bytes: Hex) =>
  keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,bytes32"), [tag(name), keccak256(bytes)]),
  );
export function bridgeTreeID(
  r: Pick<RootIdentity, "sourceDomain" | "bridgeVersion" | "epochCapacity">,
) {
  if (r.bridgeVersion !== bridgeVersionV1) throw Error("unsupported bridge version");
  return keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,bytes32,uint64"), [
      tag("TREE_ID"),
      r.sourceDomain,
      r.epochCapacity,
    ]),
  );
}
const refCodec = parseAbiParameters("bytes32,uint64,uint64,bytes32,uint32,bytes32");
const exactCodec = parseAbiParameters("uint64,bytes32");
const historicalCodec = parseAbiParameters("uint64,bytes32,bytes[],bytes[],bytes[]");
export function encodeAcceptedOpening({ height, acceptedID, outboxAccount, tree }: Opening) {
  if (!outboxAccount.length && !tree.count.length && !tree.root.length)
    return encodeAbiParameters(exactCodec, [height, acceptedID]);
  return encodeAbiParameters(historicalCodec, [
    height,
    acceptedID,
    outboxAccount,
    tree.count,
    tree.root,
  ]);
}
export function decodeAcceptedOpening(raw: Hex) {
  const [height, acceptedID, outboxAccount = [], count = [], root = []] = decodeAbiParameters(
    raw.length === 130 ? exactCodec : historicalCodec,
    raw,
  );
  const proof = { height, acceptedID, outboxAccount, tree: { count, root } };
  if (encodeAcceptedOpening(proof) !== raw) throw Error("noncanonical RootProof");
  return proof;
}
export function readRootRef(raw: Hex, expectedRef?: Hash) {
  if (expectedRef !== undefined && tagged("ROOT_REF", raw) !== expectedRef)
    throw Error("RootRef identity mismatch");
  const ref = decodeAbiParameters(refCodec, raw);
  if (encodeAbiParameters(refCodec, ref) !== raw) throw Error("noncanonical RootRef");
  const [sourceDomain, epochCapacity, rootGlobalCount, root, tileFormatVersion, evidenceID] = ref;
  if (!epochCapacity || !rootGlobalCount || root === zeroHash || evidenceID === zeroHash)
    throw Error("invalid RootRef");
  const epoch = (rootGlobalCount - 1n) / epochCapacity,
    epochStartNonce = epoch * epochCapacity;
  const identity = {
    sourceDomain,
    epochCapacity,
    rootGlobalCount,
    root,
    bridgeVersion: bridgeVersionV1,
    epoch,
    epochStartNonce,
    epochCount: rootGlobalCount - epochStartNonce,
  };
  return { identity, tileFormatVersion, evidenceID, rootID: bridgeRootIdentityID(identity) };
}

const recordCodec = parseAbiParameters(
  "bytes32 batchCommitment,bytes32 proofConfigHash,(uint64 consensusHeight,bytes32 consensusBlockID,bytes32 consensusStateRoot,uint64 executionHeight,bytes32 executionBlockHash,bytes32 executionStateRoot,(bool present,bytes32 identity,bytes32 root,uint64 count) outbox) postAnchor",
);
export const settlementRecord = [
  {
    type: "function",
    name: "readAcceptedRecord",
    stateMutability: "view",
    inputs: [{ name: "height", type: "uint64" }],
    outputs: [
      { name: "record", type: "tuple", components: recordCodec },
      { name: "id", type: "bytes32" },
    ],
  },
] as const;
const evidenceCodec = [...recordCodec, { type: "bytes" }] as const;
export const contracts = parseAbi([
  "struct Envelope { address sourceSender; uint8 messageType; bytes payload; }",
  "struct MessageRange { uint64 rootCount; bytes rootProof; uint64 startNonce; Envelope[] messages; bytes32[] auxiliaryHashes; }",
  "function executeMessages(MessageRange[] ranges,uint64 gasFloor,bool requireAll)",
  "function cancelAsset(MessageRange one)",
  "function authenticatedRoots(uint64 count,bytes32 root) view returns (bytes32)",

  "function network() view returns (bytes32)",
  "function settlementInstance() view returns (bytes32)",
  "function settlement() view returns (address)",
  "function historyRegistry() view returns (address)",
  "function outbox() view returns (address)",
  "function outboxCodeHash() view returns (bytes32)",
]);
type RecordData = ReturnType<typeof decodeAbiParameters<typeof recordCodec>>;

type Opening = {
  height: bigint;
  acceptedID: Hash;
  outboxAccount: readonly Hex[];
  tree: { count: readonly Hex[]; root: readonly Hex[] };
};
export function staticRootObjects(identity: RootIdentity, proof: Opening, record: RecordData) {
  const rootIdentity = bridgeRootIdentityID(identity);
  const tree = bridgeTreeID(identity);
  const evidenceBytes = encodeAbiParameters(evidenceCodec, [
    ...record,
    encodeAcceptedOpening(proof),
  ]);
  const evidence = tagged("ROOT_EVIDENCE", evidenceBytes);
  const refBytes = encodeAbiParameters(refCodec, [
    identity.sourceDomain,
    identity.epochCapacity,
    identity.rootGlobalCount,
    identity.root,
    tileFormatV1,
    evidence,
  ]);

  const rootRef = tagged("ROOT_REF", refBytes);
  return {
    manifest: {
      tree,
      epoch: String(identity.epoch),
      count: String(identity.epochCount),
      tileFormatVersion: tileFormatV1,
      rootIdentity,
      evidence,
      rootRef,
    },
    objects: {
      [`v1/rootrefs/${rootRef}.bin`]: refBytes,
      [`v1/root-evidence/${evidence}.bin`]: evidenceBytes,
    },
  };
}
type Deployment = { Account: Address; CodeHash: Hash };
export type StaticExecutionRoute = {
  dispatcher: Address;
  receiver: Deployment;
  settlementDeployment: Deployment;
  registry: Address;
  settlement: Address;
  network: Hash;
  instance: Hash;
  chainId: number;
  genesisHash: Hash;
};

export async function checkRoute(
  client: PublicClient,
  route: StaticExecutionRoute,
  blockHash: Hash,
) {
  const fixed = { blockHash, requireCanonical: true } as const;
  async function proxy(address: Address, approved: Deployment) {
    if (address.toLowerCase() !== approved.Account.toLowerCase())
      throw Error("unapproved proxy address");
    const code = await client.getCode({ address, ...fixed });
    if (!code || keccak256(code) !== approved.CodeHash) throw Error("unapproved proxy code");
  }
  const [settlement, registry, network, instance] = await Promise.all([
    client.readContract({
      address: route.dispatcher,
      abi: contracts,
      functionName: "settlement",
      ...fixed,
    }),
    client.readContract({
      address: route.settlement,
      abi: contracts,
      functionName: "historyRegistry",
      ...fixed,
    }),
    client.readContract({
      address: route.settlement,
      abi: contracts,
      functionName: "network",
      ...fixed,
    }),
    client.readContract({
      address: route.settlement,
      abi: contracts,
      functionName: "settlementInstance",
      ...fixed,
    }),
    proxy(route.dispatcher, route.receiver),
    proxy(route.settlement, route.settlementDeployment),
  ]);
  if (
    settlement.toLowerCase() !== route.settlement.toLowerCase() ||
    registry.toLowerCase() !== route.registry.toLowerCase() ||
    network !== route.network ||
    instance !== route.instance
  )
    throw Error("target deployment differs from wallet configuration");
  // Only sealed epochs need these getters. Reuse the deployment once a
  // proof has opened it, but verify each opening at its own Accepted state.
  let deployment: readonly [Address, Hash] | undefined;
  async function verifySealed(state: Hash, identity: RootIdentity, proof: Opening) {
    const target = { ...fixed, address: route.dispatcher, abi: contracts };
    const approved =
      deployment ??
      (await Promise.all([
        client.readContract({ ...target, functionName: "outbox" }),
        client.readContract({ ...target, functionName: "outboxCodeHash" }),
      ]));
    await verifyOutboxOpening(
      state,
      ...approved,
      identity,
      proof.outboxAccount,
      proof.tree.count,
      proof.tree.root,
    );
    deployment = approved;
  }
  return { fixed, verifySealed };
}
type Tx = { to: Address; data: Hex; value: bigint };
export type MessageRange = {
  tree: Hash;
  epoch: bigint;
  nonce: bigint;
  width?: bigint;
  expectedMessageID?: Hash;
};

class CatalogRootMismatch extends Error {}
class OutsideRootRange extends Error {}

// A plan is private to one public call. Candidates run sequentially and only
// successful target checks are reusable at the pinned canonical block.
function executionPlan(
  origin: URL,
  client: PublicClient,
  configured: StaticExecutionRoute,
  reader: StaticReader,
  view?: { hash: Hash },
) {
  // Keep every call and returned transaction bound to the configuration we verify.
  const route = structuredClone(configured);
  let chainChecked = false;
  let hash = view?.hash;
  let verified: Awaited<ReturnType<typeof checkRoute>> | undefined;
  async function pin() {
    return (hash ??= (await client.getBlock({ blockTag: "latest" })).hash);
  }
  return {
    origin,
    client,
    route,
    reader,
    pin,
    async checkChain() {
      if (chainChecked) return;
      const [chainId, genesis] = await Promise.all([
        client.getChainId(),
        client.getBlock({ blockNumber: 0n }),
      ]);
      if (chainId !== route.chainId || genesis.hash !== route.genesisHash)
        throw Error("invalid target chain");
      chainChecked = true;
    },
    async checkedRoute() {
      return (verified ??= await checkRoute(client, route, await pin()));
    },
  };
}

type ExecutionPlan = ReturnType<typeof executionPlan>;
export type DeliveryRequest = MessageRange & {
  gasFloor?: bigint;
  requireAll?: boolean;
  cancel?: boolean;
  account?: Address;
};
export function asEnvelope(raw: Hex) {
  const [sourceSender, messageType, payload] = bridgeEnvelope(raw);
  return { sourceSender, messageType, payload };
}
export type WireRange = {
  rootCount: bigint;
  rootProof: Hex;
  startNonce: bigint;
  messages: readonly ReturnType<typeof asEnvelope>[];
  auxiliaryHashes: readonly Hash[];
};
export function encodeDelivery(
  one: WireRange,
  options: Pick<DeliveryRequest, "gasFloor" | "requireAll" | "cancel">,
) {
  if (options.cancel) {
    if (one.messages.length !== 1 || one.messages[0].messageType !== 1)
      throw Error("cancellation requires one asset message");
    return encodeFunctionData({ abi: contracts, functionName: "cancelAsset", args: [one] });
  }
  return encodeFunctionData({
    abi: contracts,
    functionName: "executeMessages",
    args: [[one], options.gasFloor ?? 0n, options.requireAll ?? false],
  });
}

export async function staticExecution(
  origin: URL,
  client: PublicClient,
  route: StaticExecutionRoute,
  wanted: DeliveryRequest,
  rootRef: Hash,
  expectedRoot?: Hash,
  reader = new StaticReader(),
  view?: { hash: Hash },
): Promise<Tx[]> {
  const { transaction } = await buildExecution(
    executionPlan(origin, client, route, reader, view),
    wanted,
    rootRef,
    expectedRoot,
  );
  return [transaction];
}

async function openRange(
  plan: ExecutionPlan,
  wanted: DeliveryRequest,
  rootRef: Hash,
  expectedRoot?: Hash,
) {
  if (!isHash(rootRef)) throw Error("invalid root reference");
  const { origin, reader } = plan;
  await plan.checkChain();
  const raw = toHex(await reader.read(origin, `v1/rootrefs/${rootRef}.bin`, 192));
  const ref = readRootRef(raw, rootRef);
  const { identity: r, tileFormatVersion, rootID } = ref;
  if (expectedRoot && rootID !== expectedRoot)
    throw new CatalogRootMismatch("entry belongs to another root");
  if (tileFormatVersion !== tileFormatV1) throw Error("unsupported tile format version");

  const tree = bridgeTreeID(r);
  const index = wanted.nonce - r.epochStartNonce;
  if (tree !== wanted.tree || r.epoch !== wanted.epoch || index < 0n || index >= r.epochCount)
    throw new OutsideRootRange("requested message outside authenticated root identity");
  const width = wanted.width ?? 1n;
  if (width < 1n || width > r.epochCount - index)
    throw new OutsideRootRange("range outside authenticated epoch");
  if (wanted.expectedMessageID !== undefined && width !== 1n)
    throw Error("receipt must identify a single message");
  if (wanted.cancel && width !== 1n) throw Error("cancellation requires one asset message");

  const canonicals: Hex[] = [];
  let remaining = 2 * 1024 * 1024;
  for (let offset = 0n; offset < width; offset++) {
    const path = `v1/trees/${tree}/epochs/${r.epoch}/messages/${index + offset}`;
    const raw = await reader.envelope(origin, path, remaining, (bytes) => {
      const message = parseWalletMessage(toHex(bytes), {
        direction: "m2e",
        domain: r.sourceDomain,
        nonce: wanted.nonce + offset,
      });

      if (wanted.expectedMessageID !== undefined && message.messageID !== wanted.expectedMessageID)
        throw Error("published message differs from source receipt");
    });
    const canonical = toHex(raw);
    remaining -= raw.length;
    canonicals.push(canonical);
  }
  const aux = await staticRangeProof(
    origin,
    { tileFormatVersion, tree, epoch: r.epoch },
    r.root,
    r.epochCount,
    index,
    canonicals.map((raw, i) => bridgeMessageID(r.sourceDomain, wanted.nonce + BigInt(i), raw)),
    reader,
  );
  return { ref, bytes: raw, canonicals, aux };
}

// Check a mirror independently of the receiver cache, even after delivery.
export async function verifyPublishedRange(
  origin: URL,
  client: PublicClient,
  route: StaticExecutionRoute,
  wanted: MessageRange,
  rootRef: Hash,
) {
  const plan = executionPlan(origin, client, route, new StaticReader());
  const { ref, bytes } = await openRange(plan, wanted, rootRef);
  return { ...ref, bytes, proof: await readRootEvidence(plan, ref) };
}

async function readRootEvidence(
  plan: ExecutionPlan,
  { identity: r, evidenceID }: ReturnType<typeof readRootRef>,
) {
  const { origin, client, route, reader } = plan;
  const { fixed, verifySealed } = await plan.checkedRoute();
  const blob = toHex(
    await reader.read(origin, `v1/root-evidence/${evidenceID}.bin`, 2 * 1024 * 1024),
  );
  if (tagged("ROOT_EVIDENCE", blob) !== evidenceID) throw Error("root evidence identity mismatch");
  const evidence = decodeAbiParameters(evidenceCodec, blob);
  if (encodeAbiParameters(evidenceCodec, evidence) !== blob)
    throw Error("noncanonical RootEvidence");
  const [batchCommitment, proofConfigHash, post, proof] = evidence;
  const record = encodeAbiParameters(recordCodec, [batchCommitment, proofConfigHash, post]);
  const opening = decodeAcceptedOpening(proof);
  const { height, acceptedID } = opening;

  const acceptedCodec = [
    ...parseAbiParameters("bytes32,bytes32,bytes32,bytes32,bytes32"),
    recordCodec[2],
  ] as const;
  const computed = keccak256(
    encodeAbiParameters(acceptedCodec, [
      tag("ACCEPTED"),
      route.network,
      route.instance,
      batchCommitment,
      proofConfigHash,
      post,
    ]),
  );
  if (computed !== acceptedID || post.consensusHeight !== height || !post.outbox.present)
    throw Error("AcceptedRecord identity mismatch");
  if (post.outbox.identity !== r.sourceDomain) throw Error("wrong Accepted Outbox domain");
  if (post.outbox.count === r.rootGlobalCount) {
    if (proof.length !== 130 || post.outbox.root !== r.root)
      throw Error("root differs from Accepted checkpoint");
  } else {
    if (post.outbox.count <= r.rootGlobalCount || r.epochCount !== r.epochCapacity)
      throw Error("invalid sealed Epoch");
    await verifySealed(post.executionStateRoot, r, opening);
  }
  const [installed, installedID] = await client.readContract({
    address: route.settlement,
    abi: settlementRecord,
    functionName: "readAcceptedRecord",
    args: [height],
    ...fixed,
  });
  if (
    installedID !== acceptedID ||
    encodeAbiParameters(recordCodec, [
      installed.batchCommitment,
      installed.proofConfigHash,
      installed.postAnchor,
    ]) !== record
  )
    throw Error("AcceptedRecord differs from target settlement");
  return proof;
}

async function buildRange(
  plan: ExecutionPlan,
  wanted: DeliveryRequest,
  rootRef: Hash,
  expectedRoot?: Hash,
) {
  const { client, route } = plan;
  const { ref, canonicals, aux } = await openRange(plan, wanted, rootRef, expectedRoot);
  const { identity: r, rootID } = ref;
  const { fixed } = await plan.checkedRoute();
  const digest = await client.readContract({
    ...fixed,
    address: route.dispatcher,
    abi: contracts,
    functionName: "authenticatedRoots",
    args: [r.rootGlobalCount, r.root],
  });
  const authenticationEvidence = digest === zeroHash ? await readRootEvidence(plan, ref) : "0x";
  const range = {
    rootCount: r.rootGlobalCount,
    rootProof: authenticationEvidence,
    startNonce: wanted.nonce,
    messages: canonicals.map(asEnvelope),
    auxiliaryHashes: aux,
  };
  return { rootRef, rootID, range };
}

async function buildExecution(
  plan: ExecutionPlan,
  wanted: DeliveryRequest,
  rootRef: Hash,
  expectedRoot?: Hash,
) {
  const { range } = await buildRange(plan, wanted, rootRef, expectedRoot);
  const { fixed } = await plan.checkedRoute();
  const to = plan.route.dispatcher;
  const data = encodeDelivery(range, wanted);
  await plan.client.call({ to, data, account: wanted.account, ...fixed });
  return {
    rootRef,
    transaction: { to, data, value: 0n },
  };
}

/** Try permanent and live references, evidence for those roots, then other covering roots. */
export async function discoverStaticExecution(
  origin: URL,
  client: PublicClient,
  route: StaticExecutionRoute,
  wanted: DeliveryRequest,
  reader = new StaticReader(),
  view?: { hash: Hash },
) {
  const { rootRef, transaction } = await discover(
    executionPlan(origin, client, route, reader, view),
    wanted,
    buildExecution,
  );
  return { rootRef, transactions: [transaction] };
}

async function discover<T>(
  plan: ExecutionPlan,
  wanted: DeliveryRequest,
  build: (...args: Parameters<typeof buildRange>) => Promise<T>,
) {
  const { origin, reader } = plan;
  if (!isHash(wanted.tree) || wanted.epoch < 0n || wanted.nonce < 0n)
    throw Error("invalid message locator");
  const base = `v1/trees/${wanted.tree}/epochs/${wanted.epoch}`;
  const json = async (path: string) =>
    JSON.parse(new TextDecoder().decode(await reader.read(origin, path, 65536)));
  await plan.pin();
  const tried = new Set<Hash>();
  const uncovered = new Set<Hash>();
  let last: unknown;
  const attempt = async (id: unknown, expectedRoot?: Hash) => {
    if (typeof id !== "string" || !isHash(id) || tried.has(id)) return;
    tried.add(id);
    try {
      return await build(plan, wanted, id, expectedRoot);
    } catch (error) {
      if (error instanceof CatalogRootMismatch) tried.delete(id);
      if (error instanceof OutsideRootRange && expectedRoot) uncovered.add(expectedRoot);
      last = error;
    }
  };
  async function* history(dir: string) {
    let { page } = await json(dir + "/index.json");
    const seen = new Set<Hash>();
    while (page) {
      if (!isHash(page) || seen.has(page) || seen.size >= 4096)
        throw Error("invalid static history chain");
      seen.add(page);
      const bytes = await reader.read(origin, dir + "/pages/" + page + ".json", 65536);
      if (keccak256(bytes) !== page) throw Error("static history page digest mismatch");
      const entry = JSON.parse(new TextDecoder().decode(bytes));
      yield entry.rootRef;
      page = entry.previous;
    }
  }
  const roots = new Set<Hash>();
  for (const file of ["latest.json", "live.json"]) {
    try {
      const preferred = await json(base + "/" + file);
      if (!preferred || !isHash(preferred.rootIdentity)) continue;
      roots.add(preferred.rootIdentity);
      const result = await attempt(preferred.rootRef, preferred.rootIdentity);
      if (result) return result;
    } catch (error) {
      last = error;
    }
  }
  for (const root of roots) {
    if (uncovered.has(root)) continue;
    try {
      for await (const ref of history("v1/root-evidence/" + root)) {
        const result = await attempt(ref, root);
        if (result) return result;
      }
    } catch (error) {
      last = error;
    }
  }
  for await (const ref of history(base + "/roots")) {
    const result = await attempt(ref);
    if (result) return result;
  }
  throw Error("no usable published root for message", { cause: last });
}

/** Construct one ordinary transaction covering independently located ranges, in caller order. */
export async function discoverStaticBatch(
  origin: URL,
  client: PublicClient,
  route: StaticExecutionRoute,
  wanted: readonly (MessageRange & { rootRef?: Hash })[],
  reader = new StaticReader(),
) {
  // Both fresh Dispatchers apply the same workload bounds before any target call.
  if (!wanted.length || wanted.length > 32) throw Error("invalid execution batch range count");
  if (wanted.some((r) => (r.width ?? 1n) < 1n))
    throw Error("invalid execution batch message count");
  const ranges: WireRange[] = [];
  const seen = new Set<Hash>();
  const positions = new Set<bigint>();

  const plan = executionPlan(origin, client, route, reader);
  await plan.pin();
  const refs: Hash[] = [];
  // Validate each range independently. Only the ordered transaction sees
  // state changes made by preceding ranges.
  for (const request of wanted) {
    const { rootRef, rootID, range } =
      request.rootRef === undefined
        ? await discover(plan, request, buildRange)
        : await buildRange(plan, request, request.rootRef);
    refs.push(rootRef);
    for (let i = 0; i < range.messages.length; i++) {
      const nonce = request.nonce + BigInt(i);
      if (positions.has(nonce)) throw Error("overlapping source positions");
      positions.add(nonce);
    }
    ranges.push(seen.has(rootID) ? { ...range, rootProof: "0x" } : range);
    seen.add(rootID);
  }
  const data = encodeFunctionData({
    abi: contracts,
    functionName: "executeMessages",
    args: [ranges, 0n, false],
  });

  const { fixed } = await plan.checkedRoute();
  await client.call({ to: plan.route.dispatcher, data, ...fixed });
  return {
    rootRefs: refs,
    transactions: [{ to: plan.route.dispatcher, data, value: 0n }],
  };
}
