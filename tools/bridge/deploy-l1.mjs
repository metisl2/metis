// Deploy the Generic L1 contracts for a funded local development settlement.
import { genesisConfig } from "../deployment/genesis.mjs";
import { deployLocal } from "../deployment/l1.mjs";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join, resolve } from "node:path";
import {
  createWalletClient,
  keccak256,
  createPublicClient,
  defineChain,
  bytesToHex,
  http,
  parseGwei,
} from "viem";
import { businessOwner as account, upgradeOwner } from "./accounts.mjs";
import { bridgeSourceDomain } from "@metisl2/sdk/bridge";
import { parseProtocolJSON } from "../da/protocol-json.mjs";

const [work, manifestFile, runtimesFile, kind] = process.argv.slice(2);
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
  outboxInstanceId: b.L1OutboxInstance,
  messageVersion: 1,
  commitmentVersion: 1,
  direction: 0,
};
const m2e = {
  ...e2m,
  sourceChainId: e2m.targetChainId,
  sourceNetworkInstanceId: m.Instance,
  targetChainId: e2m.sourceChainId,
  targetNetworkInstanceId: route.genesisHash,
  outboxInstanceId: b.L2OutboxInstance,
  direction: 1,
};
function instances(descriptor, t) {
  const ids = [descriptor.outboxInstanceId];
  if (t?.ActivationBlock) ids.push(t.SuccessorInstance);
  return ids.map((id) => ({
    id,
    domain: bridgeSourceDomain({ ...descriptor, outboxInstanceId: id }),
  }));
}
const settlementDir = resolve(work, "settlement-deployment");
const issuance = parseGwei(String(m.ReserveGwei));
const backing =
  kind === "metis" ? parseGwei(String(BigInt(m.SupplyGwei) - BigInt(m.ReserveGwei))) : 0n;
assert(issuance >= backing, "fixed METIS issuance cannot support Genesis circulation");
const config = genesisConfig(
  "bridge",
  {
    genesisDirectory: join(work, "source"),
    settlementDirectory: settlementDir,
    hardfork: "osaka",
    deployer: account.address,
    owner: account.address,
    upgradeOwner: upgradeOwner.address,
    nonce: await reader.getTransactionCount({ address: account.address, blockTag: "pending" }),
    baseFee: 1,
    perByteFee: 1,
    perGasFee: 1,
    issuanceWei: issuance,
    funding: {
      upgradeOwnerWei: parseGwei("10000000"),
      backingWei: kind === "metis" ? backing : undefined,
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
  ERC20Adapter: adapter,
  DevelopmentERC20: asset,
  METIS: metis,
} = c;
if (b.ReceiverUpgrade?.ActivationBlock) {
  const next = b.ReceiverUpgrade.Implementation;
  if (!(await reader.getCode({ address: next.Account }))) {
    const wallet = createWalletClient({ account, chain, transport: http(el0) });
    const hash = await wallet.sendTransaction({
      data: readFileSync(join(work, "receiver-init.hex"), "utf8"),
    });
    const receipt = await reader.waitForTransactionReceipt({ hash, pollingInterval: 500 });
    assert.equal(receipt.status, "success");
    assert.equal(receipt.contractAddress.toLowerCase(), next.Account.toLowerCase());
  }
  assert.equal(keccak256(await reader.getCode({ address: next.Account })), next.CodeHash);
}
const nativeTransfer = c.NativeTransfer.address;
const funding =
  kind === "metis" ? await reader.getBlock({ blockNumber: BigInt(deploymentBlock) }) : undefined;
const binding = (entry) => ({ Account: entry.address, CodeHash: entry.codeHash });
console.log(
  JSON.stringify({
    nativeTransfer,
    metisBackingWei: backing.toString(),
    metisFundingBlockHash: funding?.hash,
    upgradeOwner: upgradeOwner.address,
    l1Hub: hub.address,
    l1Registry: registry.address,
    l1Adapter: adapter.address,
    l1Token: asset.address,
    l1MetisToken: metis.address,
    l1HubFromBlock: hub.blockNumber,
    l1Dispatcher: receiver.address,
    l1Escrow: escrow.address,
    l1Factory: factory.address,
    settlement: route.address,
    Settlement: b.Settlement,
    ReceiverUpgrade: b.ReceiverUpgrade,
    epochCapacity: b.EpochCapacity,
    outboxInstances: { e2m: instances(e2m, b.L1Transition), m2e: instances(m2e, b.L2Transition) },
    l1OutboxInstance: b.L1OutboxInstance,
    l2OutboxInstance: b.L2OutboxInstance,
    Hub: { Proxy: binding(hub), Implementation: binding(c.HubImplementation) },
    Receiver: { Proxy: binding(receiver), Implementation: binding(c.DispatcherImplementation) },
  }),
);
