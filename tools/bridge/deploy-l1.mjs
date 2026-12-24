// Deploy the Generic L1 contracts for a funded local development settlement.
import { genesisConfig } from "../deployment/genesis.mjs";
import { deployLocal } from "../deployment/l1.mjs";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { createPublicClient, defineChain, bytesToHex, http, parseGwei } from "viem";
import { businessOwner as account, upgradeOwner } from "./accounts.mjs";
import { bridgeSourceDomain } from "@metisl2/sdk/bridge";
import { parseProtocolJSON } from "../da/protocol-json.mjs";

const [work, manifestFile, runtimesFile] = process.argv.slice(2);
if (!runtimesFile)
  throw Error("usage: node tools/bridge/deploy-l1.mjs WORK GENESIS_MANIFEST GENESIS_CODE_HASHES");
const json = (p) => parseProtocolJSON(readFileSync(p));
const m = json(manifestFile),
  b = m.GenericBridge;
const route = json(join(work, "route.json"));
const { el0 } = json(join(work, "sources.json"));
const chain = defineChain({
  id: 754157,
  name: "Metis local Ethereum development",
  nativeCurrency: { name: "Ether", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [el0] } },
});
const reader = createPublicClient({ transport: http(el0) });
assert.equal(await reader.getChainId(), chain.id);
assert.equal(b.L1ChainID, chain.id);
assert.equal((await reader.getBlock({ blockNumber: 0n })).hash, route.genesisHash);
const e2m = {
  sourceChainId: BigInt(b.L1ChainID),
  sourceNetworkInstanceId: route.genesisHash,
  targetChainId: BigInt(m.ChainID),
  targetNetworkInstanceId: m.Instance,
  outboxInstanceId: b.L1OutboxInstanceID,
  bridgeVersion: b.L1BridgeVersion,
  direction: 0,
};
const m2e = {
  ...e2m,
  sourceChainId: e2m.targetChainId,
  sourceNetworkInstanceId: m.Instance,
  targetChainId: e2m.sourceChainId,
  targetNetworkInstanceId: route.genesisHash,
  outboxInstanceId: b.L2OutboxInstanceID,
  bridgeVersion: b.L2BridgeVersion,
  direction: 1,
};
function instance(descriptor) {
  return {
    id: descriptor.outboxInstanceId,
    domain: bridgeSourceDomain(descriptor),
    bridgeVersion: descriptor.bridgeVersion,
  };
}
const settlementDir = resolve(work, "settlement-deployment");
const issuance = parseGwei(String(m.ReserveGwei));
const backing = parseGwei(String(BigInt(m.SupplyGwei) - BigInt(m.ReserveGwei)));
assert(issuance >= backing, "fixed METIS issuance cannot support Genesis circulation");
const config = genesisConfig(
  "bridge",
  {
    genesisDirectory: join(work, "source"),
    settlementDirectory: settlementDir,

    deployer: account.address,
    owner: account.address,
    upgradeOwner: upgradeOwner.address,
    nonce: await reader.getTransactionCount({ address: account.address, blockTag: "pending" }),
    baseFee: 1,
    perByteFee: 1,
    perGasFee: 1,
    assetFee: 50000,
    registryOwner: account.address,
    dispatcherOwner: account.address,
    outboxOwner: account.address,
    vaultOwner: account.address,
    issuanceWei: issuance,
    funding: {
      upgradeOwnerWei: parseGwei("10000000"),
      backingWei: backing,
    },
  },
  { manifest: m, chainId: chain.id, genesisHash: route.genesisHash, hashes: json(runtimesFile) },
);
const dir = join(work, "bridge-deployment");
const {
  record: { contracts: c, deploymentBlock },
} = await deployLocal("bridge", dir, config, el0, [
  "--private-key",
  bytesToHex(account.getHdKey().privateKey),
]);
const {
  Hub: hub,
  Dispatcher: receiver,
  Registry: registry,
  CallerFactory: factory,
  Escrow: escrow,
  Vault: vault,
  DevelopmentERC20: asset,
  METIS: metis,
} = c;
const nativeTransfer = c.NativeTransfer.address;
const funding = await reader.getBlock({ blockNumber: BigInt(deploymentBlock) });
const binding = (entry) => ({ Account: entry.address, CodeHash: entry.codeHash });
console.log(
  JSON.stringify({
    nativeTransfer,
    metisBackingWei: backing.toString(),
    metisFundingBlockHash: funding?.hash,
    upgradeOwner: upgradeOwner.address,
    l1Hub: hub.address,
    l1Registry: registry.address,
    l1Vault: vault.address,
    l1Token: asset.address,
    l1MetisToken: metis.address,
    l1HubFromBlock: hub.blockNumber,
    l1Dispatcher: receiver.address,
    l1Escrow: escrow.address,
    l1Factory: factory.address,
    settlement: route.address,
    Settlement: b.Settlement,
    epochCapacity: b.EpochCapacity,
    outboxInstances: { e2m: instance(e2m), m2e: instance(m2e) },
    Hub: binding(hub),
    Registry: binding(registry),
    Receiver: binding(receiver),
    Escrow: binding(escrow),
  }),
);
