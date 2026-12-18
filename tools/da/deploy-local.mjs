// Deploy the publication route on the isolated, funded Fulu development chain.
import { execFileSync } from "node:child_process";
import { randomBytes } from "node:crypto";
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
  createWalletClient,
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
const wallets = ["publisher", "relay"].map((name) => {
  const KeystoreFile = join(work, name + ".keystore.json"),
    PasswordFile = join(work, name + ".password");
  writeFileSync(PasswordFile, randomBytes(32).toString("hex"), { mode: 0o600, flag: "wx" });
  const { Address } = JSON.parse(
    execFileSync("go", [
      "run",
      "./cmd/metis-key",
      "generate",
      "--algorithm",
      "secp256k1",
      "--light",
      "--key-file",
      KeystoreFile,
      "--password-file",
      PasswordFile,
    ]),
  );
  return { name, KeystoreFile, PasswordFile, Address };
});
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
    publishers: wallets.map((w) => w.Address),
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
  rangeVerifier = c.RangeVerifier.address;
const implementation = c.SettlementImplementation.address;
const { SettlementInstance: instance, SettlementProfile: settlementProfile } = plan.genesisBindings;
writeFileSync(join(work, "registrar.key"), bytesToHex(registrar.getHdKey().privateKey), {
  mode: 0o600,
});
const funder = createWalletClient({ account, chain, transport: http(el0) });
for (const { name, KeystoreFile, PasswordFile, Address } of wallets) {
  const hash = await funder.sendTransaction({ to: Address, value: parseEther("1") });
  if ((await reader.waitForTransactionReceipt({ hash })).status !== "success")
    throw Error("test publisher funding failed");
  writeFileSync(
    join(work, name + ".account.json"),
    stringifyProtocolJSON({
      Domain: { Genesis: genesisHash, ChainID: chain.id, Sender: Address, AllowReorg: true },
      KeystoreFile,
      PasswordFile,
      RPC: el0,
      Network: join(work, "source"),
      Route: join(work, "route.json"),
      JournalRoot: join(work, "journal"),
      TaskDirectory: join(work, name + ".tasks"),
      StatusFile: join(work, name + ".status.json"),
      DailyBudgetWei: parseEther("1"),
      MinBalanceWei: 0,
      Recovery: { BumpCooldown: "1s" },
    }),
  );
}
writeFileSync(
  join(work, "publication-permit.json"),
  stringifyProtocolJSON({
    Target: {
      GenesisHash: genesisHash,
      ChainID: String(chain.id),
      Address: address,
      Instance: instance,
      Profile: settlementProfile,
    },
    FirstIndex: 0,
    LastIndex: 255,
    Expires: "2100-01-01T00:00:00Z",
    Authorization: keccak256(stringToHex("dev-publication")),
    AllowAutoReplace: true,
    AllowRebroadcast: true,
    GasLimit: 1000000,
    TipCapWei: 100000000000n,
    FeeCapWei: 200000000000n,
    BlobFeeCapWei: 100000000000n,
    MaxNetworkFeeWei: parseEther("0.4"),
    CumulativeBudgetWei: parseEther("1"),
  }),
);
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
    registryImplementation: c.HistoryRegistryImplementation.address,
    registryImplementationCodeHash: c.HistoryRegistryImplementation.codeHash,
    registryUpgrade: manifest.GenericBridge?.RegistryUpgrade && {
      activationBlock: manifest.GenericBridge.RegistryUpgrade.ActivationBlock,
      implementation: manifest.GenericBridge.RegistryUpgrade.Implementation.Account,
      codeHash: manifest.GenericBridge.RegistryUpgrade.Implementation.CodeHash,
    },
    historyProfile: config.historyProfile,
    historyInstance: config.historyInstance,
    implementation,
    instance,
    network,
    proxyCodeHash,
    implementationCodeHash: c.SettlementImplementation.codeHash,
    fromBlock: blockNumber.toString(),
  }),
);
