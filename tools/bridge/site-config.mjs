// Emit only public wallet configuration for an approved bridge deployment.
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { createPublicClient, http, isAddressEqual, zeroAddress } from "viem";
import { assetRouteABI, legacyERC20Kind } from "@metisl2/sdk/wallet";
import { preservedTokens } from "../deployment/legacy.mjs";
import assert from "node:assert/strict";

const [work, l1RPC, l2RPC, mirror, ...kinds] = process.argv.slice(2);
if (!mirror)
  throw Error("usage: site-config.mjs WORK L1_RPC L2_RPC MIRROR [eth metis asset legacy]");
const load = (path) => JSON.parse(readFileSync(path, "utf8"));
const suite = load(join(work, "bridge.json"));
const route = load(join(work, "route.json"));
const manifest = load(join(work, "source/manifest.json"));
const system = load("spec/protocol/v1.json").SystemAddresses;
const bridge = manifest.GenericBridge;
const [eth, metis] = await Promise.all(
  [l1RPC, l2RPC].map(async (rpc, index) => {
    const genesisHeight = index === 0 ? 0 : (manifest.ExecutionGenesisHeight ?? 0);
    assert(Number.isSafeInteger(genesisHeight) && genesisHeight >= 0, "invalid genesis height");
    const client = createPublicClient({ transport: http(rpc) });
    const [chainId, genesis] = await Promise.all([
      client.getChainId(),
      client.getBlock({ blockNumber: BigInt(genesisHeight) }),
    ]);
    return { chainId, genesisHeight, genesisHash: genesis.hash };
  }),
);
if (
  eth.chainId !== bridge.L1ChainID ||
  eth.genesisHash !== route.genesisHash ||
  metis.chainId !== manifest.ChainID ||
  metis.genesisHash !== load(join(work, "source/commitments.json")).ExecutionBlockHash
)
  throw Error("RPC does not match deployed network");
const instance = (direction) => ({
  ...suite.outboxInstances[direction],
  capacity: bridge.EpochCapacity,
});
const specs = {
  eth: [1, zeroAddress, "ETH"],
  metis: [2, suite.l1MetisToken, "METIS"],
  asset: [3, suite.l1Token, "DUSD"],
};
const ethereum = createPublicClient({ transport: http(l1RPC) });
const target = createPublicClient({ transport: http(l2RPC) });
const original = manifest.Migration ? preservedTokens(manifest) : [];
const selected = (kinds.length ? kinds : Object.keys(specs)).flatMap((kind) => {
  if (kind === "legacy") {
    assert(
      original.length && isAddressEqual(suite.l1Registry, bridge.Registry.Account),
      "missing original registry or tokens",
    );
    const list = load(join(work, "asset-legacy-routes.json"));
    assert(Array.isArray(list) && list.length, "missing Legacy routes");
    return list.map(({ mappingCommitment, symbol }) => ({
      mappingCommitment,
      symbol,
      type: legacyERC20Kind,
    }));
  }
  assert(Object.hasOwn(specs, kind), "unknown asset kind");
  const [type, token, symbol] = specs[kind];
  const {
    commitments: [mappingCommitment],
    token: l2Asset,
  } = load(join(work, "asset-" + kind + "-routes.json"));
  return [{ mappingCommitment, symbol, type, token, l2Asset }];
});
const assets = await Promise.all(
  selected.map(async ({ mappingCommitment, symbol, type, token, l2Asset }) => {
    assert(typeof symbol === "string" && symbol.length, "missing asset symbol");
    const route = async (client, address) =>
      client.readContract({
        address,
        abi: assetRouteABI,
        functionName: "route",
        args: [mappingCommitment],
      });
    const [l, r] = await Promise.all([
      route(ethereum, suite.l1Registry),
      route(target, system.L2AssetMappingRegistry),
    ]);
    assert.deepEqual(l, r);
    const matches =
      type === legacyERC20Kind
        ? l[4] > 0 &&
          original.some(
            ({ L1Token, L2Asset }) =>
              isAddressEqual(l[0], L1Token) && isAddressEqual(l[1], L2Asset),
          )
        : l[4] === 1 && isAddressEqual(l[0], token) && isAddressEqual(l[1], l2Asset);
    assert(matches && l[2] === type && l[5] === 3, "unexpected mapping for " + symbol);
    return { mappingCommitment, symbol };
  }),
);

console.log(
  JSON.stringify(
    {
      pairs: [
        {
          name: "Local bridge",
          mirror: process.env.BRIDGE_PUBLIC_MIRROR ?? mirror,
          escrow: suite.l1Escrow,
          l1Origin: system.L1Origin,
          assets,
          l1: {
            ...eth,
            name: "Ethereum",
            rpc: process.env.BRIDGE_PUBLIC_L1_RPC ?? l1RPC,
            outbox: suite.l1Hub,
            dispatcher: suite.l1Dispatcher,
            registry: suite.l1Registry,
            factory: suite.l1Factory,
            fromBlock: Number(suite.l1HubFromBlock ?? 0),
            instance: instance("e2m"),
          },
          l2: {
            ...metis,
            name: "Metis",
            rpc: process.env.BRIDGE_PUBLIC_L2_RPC ?? l2RPC,
            outbox: system.L2Outbox,
            dispatcher: system.L2BridgeDispatcher,
            registry: system.L2AssetMappingRegistry,
            factory: system.L2CallerFactory,
            fromBlock: metis.genesisHeight,
            instance: instance("m2e"),
          },
          proof: {
            network: route.network,
            instance: route.instance,
            registry: route.registry,
            settlement: route.address,
            receiver: bridge.Receiver,
            settlementDeployment: bridge.Settlement,
          },
        },
      ],
    },
    null,
    2,
  ),
);
