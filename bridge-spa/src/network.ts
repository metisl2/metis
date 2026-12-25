import type { RefundAnchor } from "@metisl2/sdk/refund";
import {
  createPublicClient,
  http,
  parseAbi,
  type Address,
  type Hex,
  type Hash,
  type PublicClient,
} from "viem";
import {
  assetRouteABI,
  legacyERC20Kind,
  outboxABI,
  supportsAssetDirection,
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
export async function matchesNetwork(client: PublicClient, net: Network) {
  const [id, genesis] = await Promise.all([
    client.getChainId(),
    client.getBlock({ blockNumber: BigInt(net.genesisHeight) }),
  ]);
  return id === net.chainId && genesis.hash === net.genesisHash;
}
export async function verifyNetwork(client: PublicClient, net: Network) {
  if (!(await matchesNetwork(client, net)))
    throw Error("RPC network identity mismatch: " + net.name);
}
export async function verifyRoute(route: Route) {
  await Promise.all([
    verifyNetwork(route.source, route.from),
    verifyNetwork(route.target, route.to),
  ]);
}
const routeAbi = parseAbi([
  "function callerAddress(bytes32 sourceDomain,address sourceSender) view returns (address)",
]);
export type AssetMapping = Awaited<ReturnType<typeof inspectAsset>>;
export async function inspectAsset(
  r: {
    inbound: boolean;
    from: Pick<Network, "registry">;
    to: Pick<Network, "registry">;
    source: PublicClient;
    target: PublicClient;
  },
  asset: Pick<Asset, "mappingCommitment">,
) {
  async function route(client: PublicClient, address: Address) {
    return client.readContract({
      abi: assetRouteABI,
      address,
      functionName: "route",
      args: [asset.mappingCommitment],
      blockHash: (await client.getBlock()).hash,
      requireCanonical: true,
    });
  }
  const [local, remote] = await Promise.all([
    route(r.source, r.from.registry),
    route(r.target, r.to.registry),
  ]);
  if (
    local.some((v, i) => v !== remote[i]) ||
    !supportsAssetDirection(local[2], local[5], r.inbound ? "e2m" : "m2e")
  )
    throw Error("Asset route mismatch");
  return {
    decimals: local[3],
    commitment: asset.mappingCommitment,
    legacyToken: local[2] === legacyERC20Kind ? local[1] : undefined,
  };
}

export function targetCaller(r: Route, domain: Hex, account: Address) {
  return r.target.readContract({
    abi: routeAbi,
    address: r.to.factory,
    functionName: "callerAddress",
    args: [domain, account],
  });
}

export const paid = async (r: Route, id: Hash, blockHash?: Hash) =>
  (await r.source.readContract({
    address: r.from.outbox,
    abi: outboxABI,
    functionName: "debit",
    args: [id],
    blockHash: blockHash ?? (await r.source.getBlock()).hash,
    requireCanonical: true,
  })) === 2;

export async function delivery(
  p: Pair,
  r: Route,
  m: WalletMessage,
  account: Address | undefined,
  gasFloor: bigint,
  cancel: boolean,
) {
  const { prepareExecution, prepareCancellation } = await import("@metisl2/sdk/delivery");
  const route = {
    source: r.source,
    target: r.target,
    direction: r.inbound ? ("e2m" as const) : ("m2e" as const),
    domain: r.from.instance.domain,
    capacity: BigInt(r.from.instance.capacity),
    fromBlock: BigInt(r.from.fromBlock),
    outbox: r.from.outbox,
    dispatcher: r.to.dispatcher,
    settlement: p.proof.settlement,
    l1Origin: p.l1Origin,
    static: {
      mirrors: [new URL(p.mirror)],
      route: {
        ...p.proof,
        dispatcher: p.l1.dispatcher,
        chainId: p.l1.chainId,
        genesisHash: p.l1.genesisHash,
      },
    },
  };
  if (cancel) {
    if (!account) throw Error("Connect wallet to cancel");
    return prepareCancellation(route, m, { account });
  }
  return prepareExecution(route, m, { account, gasFloor });
}

export async function refund(p: Pair, r: Route, m: WalletMessage, anchor?: RefundAnchor) {
  const { prepareRefund } = await import("@metisl2/sdk/refund");
  return prepareRefund(
    {
      source: r.source,
      target: r.target,
      direction: r.inbound ? "e2m" : "m2e",
      sourceDomain: r.from.instance.domain,
      sourceOutbox: r.from.outbox,
      sourceDispatcher: r.from.dispatcher,
      targetDispatcher: r.to.dispatcher,
      settlement: p.proof.settlement,
      l1Origin: p.l1Origin,
      sourceFromBlock: BigInt(r.from.fromBlock),
      original: m,
    },
    m.messageID,
    anchor,
  );
}
