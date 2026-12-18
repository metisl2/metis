// Emit only public wallet configuration for an approved bridge deployment.
import { readFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  encodeAbiParameters,
  http,
  keccak256,
  parseAbiParameters,
  stringToHex,
  zeroAddress,
} from "viem";

const [work, l1RPC, l2RPC, mirror, ...kinds] = process.argv.slice(2);
if (!mirror) throw Error("usage: site-config.mjs WORK L1_RPC L2_RPC MIRROR [eth metis asset]");
const load = (path) => JSON.parse(readFileSync(path, "utf8"));
const suite = load(join(work, "bridge.json"));
const route = load(join(work, "route.json"));
const manifest = load(join(work, "source/manifest.json"));
const system = load("genesis/profile.json").SystemAddresses;
const bridge = manifest.GenericBridge;
const [eth, metis] = await Promise.all(
  [l1RPC, l2RPC].map(async (rpc) => {
    const client = createPublicClient({ transport: http(rpc) });
    const [chainId, genesis] = await Promise.all([
      client.getChainId(),
      client.getBlock({ blockNumber: 0n }),
    ]);
    return { chainId, genesisHash: genesis.hash };
  }),
);
if (
  eth.chainId !== bridge.L1ChainID ||
  eth.genesisHash !== route.genesisHash ||
  metis.chainId !== manifest.ChainID ||
  metis.genesisHash !== load(join(work, "source/commitments.json")).ExecutionBlockHash
)
  throw Error("RPC does not match deployed network");
const instances = (direction) =>
  suite.outboxInstances[direction].map(({ id, domain }, index) => ({
    id,
    domain,
    capacity: index
      ? (direction === "e2m" ? bridge.L1Transition : bridge.L2Transition).SuccessorCapacity
      : bridge.EpochCapacity,
  }));
const specs = {
  eth: [2, zeroAddress, "ETH"],
  metis: [3, suite.l1MetisToken, "METIS"],
  asset: [1, suite.l1Token, "DUSD"],
};
const assets = (kinds.length ? kinds : Object.keys(specs)).map((kind) => {
  const [type, token, symbol] = specs[kind];
  const assetId = keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,bytes32,uint8,address"), [
      keccak256(stringToHex("METIS_ASSET_ID_V1")),
      route.genesisHash,
      type,
      token,
    ]),
  );
  return { assetId, version: 1, symbol };
});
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
            instances: instances("e2m"),
          },
          l2: {
            ...metis,
            name: "Metis",
            rpc: process.env.BRIDGE_PUBLIC_L2_RPC ?? l2RPC,
            outbox: system.L2Outbox,
            dispatcher: system.L2BridgeDispatcher,
            registry: system.L2AssetAdapterRegistry,
            factory: system.L2CallerFactory,
            fromBlock: 0,
            instances: instances("m2e"),
          },
          proof: {
            network: route.network,
            instance: route.instance,
            settlementProfile: route.settlementProfile,
            registry: route.registry,
            settlement: route.address,
            receiver: bridge.Receiver,
            settlementDeployment: bridge.Settlement,
            receiverUpgrade: bridge.ReceiverUpgrade,
            ...(bridge.L2Transition && {
              transition: {
                primary: suite.outboxInstances.m2e[0].domain,
                successor: suite.outboxInstances.m2e[1].domain,
                activationBlock: String(bridge.L2Transition.ActivationBlock),
              },
            }),
          },
        },
      ],
    },
    null,
    2,
  ),
);
