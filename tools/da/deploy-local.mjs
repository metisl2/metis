// Deploy the publication route on the isolated, funded Gloas development chain.
import { execFileSync } from "node:child_process";
import { randomBytes } from "node:crypto";
import { deployLocal } from "../deployment/l1.mjs";
import { deployer, upgradeOwner, registrar, prover, localFundingWei } from "../bridge/accounts.mjs";
import { genesisConfig } from "../deployment/genesis.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import { existsSync, mkdtempSync, renameSync, readFileSync, writeFileSync } from "node:fs";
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
const [work, manifestPath = join(work, "source/manifest.json")] = process.argv.slice(2);
const json = (p) => JSON.parse(readFileSync(p));
const sources = json(join(work, "sources.json"));
const { bn1, el0, el1 } = sources;
const manifest = parseProtocolJSON(readFileSync(manifestPath));
const network = manifest.Instance;
const chain = defineChain({
  id: 754157,
  name: "Replay DA local Gloas",
  nativeCurrency: { name: "ETH", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [el0] } },
});
const reader = createPublicClient({ chain, transport: http(el0) });
const genesisHash = (await reader.getBlock({ blockNumber: 0n })).hash;
const dir = join(work, "settlement-deployment");
// deployLocal compares the complete configuration, including both senders, to the saved plan.
const planned = existsSync(join(dir, "plan.json"));
const wallets = ["publisher", "relay"].map((name) => {
  const keys = join(work, name + ".keys");
  // Publish a complete wallet atomically, even before the deployment dry run.
  if (!existsSync(keys) && !planned) {
    const tmp = mkdtempSync(keys + ".");
    const password = join(tmp, "password");
    writeFileSync(password, randomBytes(32).toString("hex"), { mode: 0o600, flag: "wx" });
    const { Address } = JSON.parse(
      execFileSync("go", [
        "run",
        "./cmd/metis-key",
        "generate",
        "--algorithm",
        "secp256k1",
        "--light",
        "--key-file",
        join(tmp, "keystore.json"),
        "--password-file",
        password,
      ]),
    );
    writeFileSync(join(tmp, "address"), Address);
    renameSync(tmp, keys);
  }
  const KeystoreFile = join(keys, "keystore.json");
  const PasswordFile = join(keys, "password");
  if (!existsSync(KeystoreFile) || !existsSync(PasswordFile))
    throw Error("missing local " + name + " key material");
  const Address = readFileSync(join(keys, "address"), "utf8");
  return { name, KeystoreFile, PasswordFile, Address };
});
const config = genesisConfig(
  "settlement",
  {
    genesisDirectory: join(work, "source"),

    owner: deployer.address,
    upgradeOwner: upgradeOwner.address,
    deployer: deployer.address,
    nonce: await reader.getTransactionCount({ address: deployer.address, blockTag: "pending" }),
    historyInstance: keccak256(stringToHex("Metis.Dev.HistoryRegistry")),
    publishers: wallets.map((w) => w.Address),
    provers: [prover.address],
    funding: {
      upgradeOwnerWei: localFundingWei,
      registrar: registrar.address,
      proverWei: localFundingWei,
      publisherWei: localFundingWei,
      registrarWei: localFundingWei,
    },
  },
  { manifest, chainId: chain.id, genesisHash, beacon: bn1 },
);
const { outboxDomain } = config;
const {
  plan,
  record: { contracts: c },
} = await deployLocal("settlement", dir, config, sources, [
  "--private-key",
  bytesToHex(deployer.getHdKey().privateKey),
]);
const { address, blockNumber, codeHash: proxyCodeHash } = c.Settlement;
const registry = c.HistoryRegistry.address;
const { SettlementInstance: instance } = plan.genesisBindings;
for (const { name, KeystoreFile, PasswordFile, Address } of wallets) {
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
    },
    FirstGroup: 0,
    LastGroup: 42,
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
const identity = {
  address,
  genesisHash,
  outboxDomain,
  registry,
  registryCodeHash: c.HistoryRegistry.codeHash,
  historyInstance: config.historyInstance,
  instance,
  network,
  proxyCodeHash,
  fromBlock: blockNumber.toString(),
};
writeFileSync(
  join(work, "route.json"),
  stringifyProtocolJSON({
    execution: el1,
    beacon: bn1,
    ...identity,
    registrar: registrar.address,
    registrationBudgetWei: String(parseEther("1")),
    historyVersion: config.historyVersion,
  }),
);

// Pin the development verifier independently of all subsequent publications.
// Only explicitly tagged test binaries can read this deployment approval.
const approval = stringifyProtocolJSON({
  AllowSigning: true,
  Route: identity,
  ProtocolVersion: config.initialProtocolVersion,
  HistoryVersion: config.historyVersion,
  ProofConfigHash: plan.config.proofConfigHash,
});
const pin = join(work, "recovery-approval.json");
if (existsSync(pin)) {
  if (readFileSync(pin, "utf8") !== approval) throw Error("changed recovery approval");
} else writeFileSync(pin, approval, { flag: "wx" });
