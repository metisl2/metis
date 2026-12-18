import type { RefundAnchor } from "@metisl2/sdk/refund";
import {
  createPublicClient,
  erc20Abi,
  http,
  isAddressEqual,
  parseAbi,
  type Address,
  type Hex,
  type Hash,
  type PublicClient,
} from "viem";
import {
  assetRouteABI,
  isNativePrincipal,
  type Direction,
  type WalletMessage,
} from "@metisl2/sdk/wallet";
import type { Asset, Network, Pair } from "./config";

export function connectPair(pair: Pair, direction: Direction) {
  const inbound = direction === "e2m";
  const from = inbound ? pair.l1 : pair.l2,
    to = inbound ? pair.l2 : pair.l1;
  const client = (net: Network) => createPublicClient({ transport: http(net.rpc), cacheTime: 0 });
  return {
    from,
    to,
    source: client(from),
    target: client(to),
    symbol: inbound ? "ETH" : "METIS",
    inbound,
  };
}
export type Route = ReturnType<typeof connectPair>;
export async function verifyNetwork(client: PublicClient, net: Network) {
  const [id, genesis] = await Promise.all([
    client.getChainId(),
    client.getBlock({ blockNumber: 0n }),
  ]);
  if (id !== net.chainId || genesis.hash !== net.genesisHash)
    throw Error("RPC network identity mismatch: " + net.name);
}
export async function verifyRoute(route: Route) {
  await Promise.all([
    verifyNetwork(route.source, route.from),
    verifyNetwork(route.target, route.to),
  ]);
}
const routeAbi = parseAbi([
  "function outcomes(bytes32 messageID) view returns (uint8)",
  "function refundPaid(bytes32 messageID) view returns (bool)",
  "function callerAddress(bytes32 sourceDomain,address sourceSender) view returns (address)",
]);
export async function inspectAsset(pair: Pair, r: Route, asset: Asset) {
  const [local, remote] = await Promise.all([
    r.source.readContract({
      abi: assetRouteABI,
      address: r.from.registry,
      functionName: "route",
      args: [asset.assetId, asset.version],
    }),
    r.target.readContract({
      abi: assetRouteABI,
      address: r.to.registry,
      functionName: "route",
      args: [asset.assetId, asset.version],
    }),
  ]);
  if (
    local.commitment !== remote.commitment ||
    !isAddressEqual(local.l1Escrow, pair.escrow) ||
    !(local.directions & (r.inbound ? 1 : 2))
  )
    throw Error("Asset route mismatch");
  const native = isNativePrincipal(r.inbound ? "e2m" : "m2e", local.assetType);
  const decimals = native
    ? 18
    : await r.source.readContract({
        abi: erc20Abi,
        address: local.token,
        functionName: "decimals",
      });
  return { decimals, commitment: local.commitment };
}
export function targetCaller(r: Route, domain: Hex, account: Address) {
  return r.target.readContract({
    abi: routeAbi,
    address: r.to.factory,
    functionName: "callerAddress",
    args: [domain, account],
  });
}

export const outcome = (r: Route, id: Hex, blockHash?: Hash) =>
  r.target.readContract({
    address: r.to.dispatcher,
    abi: routeAbi,
    functionName: "outcomes",
    args: [id],
    ...(blockHash ? { blockHash, requireCanonical: true } : {}),
  });
export const paid = (r: Route, id: Hex, blockHash?: Hash) =>
  r.source.readContract({
    address: r.from.dispatcher,
    abi: routeAbi,
    functionName: "refundPaid",
    args: [id],
    ...(blockHash ? { blockHash, requireCanonical: true } : {}),
  });
export async function withdrawal(p: Pair, r: Route, m: WalletMessage) {
  const instance = r.from.instances.find((i) => i.domain === m.sourceDomain);
  if (!instance) throw Error("Unknown source domain");
  const capacity = BigInt(instance.capacity);
  const { bridgeTreeID, discoverStaticExecution } = await import("@metisl2/sdk/static-execution");
  const plan = await discoverStaticExecution(
    new URL(p.mirror),
    r.target,
    {
      ...p.proof,
      dispatcher: p.l1.dispatcher,
      chainId: p.l1.chainId,
      genesisHash: p.l1.genesisHash,
    },
    {
      tree: bridgeTreeID({
        sourceDomain: m.sourceDomain,
        outboxInstanceId: instance.id,
        epochCapacity: capacity,
        commitmentVersion: 1,
      }),
      nonce: m.sourceNonce,
      epoch: m.sourceNonce / capacity,
      expectedMessageID: m.messageID,
      requireGenericSuccess: m.kind === "generic",
    },
  );
  return { tx: plan.transactions[0] };
}
export async function refund(p: Pair, r: Route, id: Hex, anchor?: RefundAnchor) {
  const { prepareRefund } = await import("@metisl2/sdk/refund");
  return prepareRefund(
    {
      source: r.source,
      target: r.target,
      direction: r.inbound ? "e2m" : "m2e",
      sourceOutbox: r.from.outbox,
      sourceDispatcher: r.from.dispatcher,
      targetDispatcher: r.to.dispatcher,
      settlement: p.proof.settlement,
      l1Origin: p.l1Origin,
      sourceFromBlock: BigInt(r.from.fromBlock),
      targetFromBlock: BigInt(r.to.fromBlock),
    },
    id,
    anchor,
  );
}
