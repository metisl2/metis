// Deploy the publication route on the isolated, funded Fulu development chain.
import { deployLocal } from "../deployment/l1.mjs";
import { businessOwner as account, upgradeOwner } from "../bridge/accounts.mjs";
import { genesisConfig } from "../deployment/genesis.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import { verifySettlementLayout } from "./accepted-layout.mjs";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  bytesToHex,
  createPublicClient,
  defineChain,
  parseEther,
  http,
  keccak256,
  stringToHex,
} from "viem";
import { mnemonicToAccount } from "viem/accounts";
const [work, manifestPath = join(work, "source/manifest.json")] = process.argv.slice(2);
const json = (p) => JSON.parse(readFileSync(p));
const { bn1, el0, el1 } = json(join(work, "sources.json"));
const manifest = parseProtocolJSON(readFileSync(manifestPath));
const network = manifest.Instance;
const relay = mnemonicToAccount("test test test test test test test test test test test junk", {
  addressIndex: 1,
});
const registrar = mnemonicToAccount("test test test test test test test test test test test junk", {
  addressIndex: 2,
});
const registrationBudget = parseEther("1");
const chain = defineChain({
  id: 754157,
  name: "Replay DA local Fulu",
  nativeCurrency: { name: "ETH", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [el0] } },
});
const reader = createPublicClient({ chain, transport: http(el0) });
const artifact = (name) => json("contracts/out/" + name + ".sol/" + name + ".json");
const settlement = artifact("L1Settlement");
verifySettlementLayout(settlement.storageLayout);
const genesisHash = (await reader.getBlock({ blockNumber: 0n })).hash;
const dir = join(work, "settlement-deployment");
const config = genesisConfig(
  "settlement",
  {
    genesisDirectory: join(work, "source"),
    hardfork: "osaka",
    owner: account.address,
    upgradeOwner: upgradeOwner.address,
    deployer: account.address,
    nonce: await reader.getTransactionCount({ address: account.address, blockTag: "pending" }),
    historyInstance: keccak256(stringToHex("Metis.Dev.HistoryRegistry")),
    historyProfile: keccak256(stringToHex("Metis.Dev.HistoryProfile")),
    settlementProfile: keccak256(stringToHex("Metis.ReplayDA.Fulu.Development")),
    publishers: [account.address, relay.address],
    provers: [relay.address],
    funding: {
      relay: relay.address,
      registrar: registrar.address,
      relayWei: parseEther("1"),
      registrarWei: registrationBudget,
    },
  },
  { manifest, chainId: chain.id, genesisHash, beacon: bn1 },
);
const { outboxDomain, successorOutboxDomain, outboxActivationE } = config;
const {
  plan,
  record: { contracts: c },
} = await deployLocal("settlement", dir, config, el0, [
  "--private-key",
  bytesToHex(account.getHdKey().privateKey),
]);
const { address, blockNumber, codeHash: proxyCodeHash } = c.Settlement;
const registry = c.HistoryRegistry.address,
  rangeVerifier = c.RangeVerifier.address,
  finality = c.AcceptedFinality.address,
  finalityVerifier = c.FinalityVerifier.address;
const implementation = c.SettlementImplementation.address;
const { SettlementInstance: instance, SettlementProfile: settlementProfile } = plan.genesisBindings;
writeFileSync(join(work, "registrar.key"), bytesToHex(registrar.getHdKey().privateKey), {
  mode: 0o600,
});
writeFileSync(join(work, "relay.key"), bytesToHex(relay.getHdKey().privateKey).slice(2), {
  mode: 0o600,
});
writeFileSync(join(work, "publisher.key"), bytesToHex(account.getHdKey().privateKey).slice(2), {
  mode: 0o600,
});
writeFileSync(
  join(work, "route.json"),
  stringifyProtocolJSON({
    execution: el1,
    beacon: bn1,
    address,
    genesisHash,
    settlementProfile,
    outboxDomain,
    successorOutboxDomain,
    outboxActivationE,
    registry,
    registryCodeHash: c.HistoryRegistry.codeHash,
    registrar: registrar.address,
    registrationBudgetWei: String(registrationBudget),
    rangeVerifier,
    finality,
    finalityVerifier,
    implementation,
    instance,
    network,
    proxyCodeHash,
    implementationCodeHash: c.SettlementImplementation.codeHash,
    fromBlock: blockNumber.toString(),
  }),
);
