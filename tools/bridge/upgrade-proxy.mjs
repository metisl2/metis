// Upgrade the L1 receiver while a real message from its previous deployment is outstanding.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import {
  concatHex,
  createPublicClient,
  createWalletClient,
  defineChain,
  getAddress,
  getContractAddress,
  http,
  keccak256,
  size,
  slice,
  stringToHex,
  toHex,
} from "viem";
import { businessOwner as account, upgradeOwner } from "./accounts.mjs";
import { implementationSlot } from "../da/accepted-layout.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "../da/protocol-json.mjs";

const role = process.argv[3] ?? "dispatcher";
if (role === "hub") {
  console.error("L1 Hub upgrade refused: the L2 Dispatcher pins its implementation at Genesis.");
  process.exit(1);
}
assert(["dispatcher", "prepare"].includes(role));
const work = resolve(process.argv[2]);
const json = (dir, name) => parseProtocolJSON(readFileSync(join(dir, name)));
const cfg = json(work, "bridge.json");
const { el0, el1 } = json(work, "sources.json");
const manifest = json(work, role === "prepare" ? "profile.json" : "source/manifest.json");
const chain = defineChain({
  id: manifest.GenericBridge.L1ChainID,
  name: "Development",
  nativeCurrency: { name: "Ether", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [el0] } },
});
const client = createPublicClient({ chain, transport: http(el1) });
const wallet = createWalletClient({ account, chain, transport: http(el0) });
const contract = "L1BridgeDispatcher";
const proxy = cfg.l1Dispatcher;
const old = cfg.Receiver.Implementation;
const adminSlot = toHex(BigInt(keccak256(stringToHex("eip1967.proxy.admin"))) - 1n, { size: 32 });
const slotAddress = async (slot, blockNumber) =>
  getAddress(slice(await client.getStorageAt({ address: proxy, slot, blockNumber }), 12));
assert.equal(await slotAddress(implementationSlot), getAddress(old.Account));
assert.equal(keccak256(await client.getCode({ address: old.Account })), old.CodeHash);
const admin = await slotAddress(adminSlot);
const adminABI = json("contracts/out", "ProxyAdmin.sol/ProxyAdmin.default.json").abi;
assert.equal(
  await client.readContract({ address: admin, abi: adminABI, functionName: "owner" }),
  upgradeOwner.address,
);
assert.equal(admin, getContractAddress({ from: proxy, nonce: 1n }));
assert.equal(keccak256(await client.getCode({ address: proxy })), cfg.Receiver.Proxy.CodeHash);
const receipt = async (hash) => {
  const r = await client.waitForTransactionReceipt({ hash, pollingInterval: 500 });
  assert.equal(r.status, "success");
  return r;
};
const artifact = contract + ".sol/" + contract + ".json";
const previous = json("contracts/out", artifact);
if (role === "prepare") {
  // Read the actual creation transaction to retain every immutable constructor dependency.
  let lo = 0n,
    hi = await client.getBlockNumber();
  while (lo < hi) {
    const mid = (lo + hi) / 2n;
    if (await client.getCode({ address: old.Account, blockNumber: mid })) hi = mid;
    else lo = mid + 1n;
  }
  const deployment = await client.getBlock({ blockNumber: lo, includeTransactions: true });
  const original = deployment.transactions.find(
    (tx) =>
      tx.to === null &&
      getContractAddress({ from: tx.from, nonce: BigInt(tx.nonce) }) === getAddress(old.Account),
  );
  assert(original, "implementation deployment transaction missing");
  const out = join(work, "upgrade-out");
  execFileSync(
    "forge",
    [
      "build",
      `contracts/l1/${contract}.sol`,
      "--via-ir",
      "--optimizer-runs",
      "50",
      "--out",
      out,
      "--cache-path",
      join(work, "upgrade-cache"),
    ],
    {
      cwd: "contracts",
      stdio: "inherit",
      env: {
        ...process.env,
        FOUNDRY_COMPILATION_RESTRICTIONS: "[]",
        FOUNDRY_ADDITIONAL_COMPILER_PROFILES: "[]",
      },
    },
  );
  const next = json(out, artifact);
  // Solc AST identifiers change when compiling a different set of entry points.
  function layout({ storage, types }) {
    const field = ({ label, slot, offset, type }) => ({
      label,
      slot,
      offset,
      type: describe(type),
    });
    const describe = (id) => {
      const { label, encoding, numberOfBytes, key, value, base, members } = types[id];
      return {
        label,
        encoding,
        numberOfBytes,
        key: key && describe(key),
        value: value && describe(value),
        base: base && describe(base),
        members: members?.map(field),
      };
    };
    return storage.map(field);
  }
  assert.deepEqual(layout(next.storageLayout), layout(previous.storageLayout));
  assert.notEqual(
    next.deployedBytecode.object,
    previous.deployedBytecode.object,
    "identical upgrade runtime",
  );
  const init = concatHex([
    next.bytecode.object,
    slice(original.input, size(previous.bytecode.object)),
  ]);
  const { contractAddress: implementation } = await receipt(
    await wallet.sendTransaction({ data: init }),
  );
  const newCodeHash = keccak256(await client.getCode({ address: implementation }));
  assert.notEqual(newCodeHash, old.CodeHash);
  const ActivationBlock = Number(deployment.number) + 320;
  writeFileSync(
    join(work, "receiver-upgrade.json"),
    stringifyProtocolJSON({
      ActivationBlock,
      Implementation: { Account: implementation, CodeHash: newCodeHash },
    }),
  );
  writeFileSync(join(work, "receiver-init.hex"), init);
  process.exit(0);
}
const { ActivationBlock, Implementation } = manifest.GenericBridge.ReceiverUpgrade;
const implementation = Implementation.Account,
  newCodeHash = Implementation.CodeHash;
assert.equal(keccak256(await client.getCode({ address: implementation })), newCodeHash);
const accepted = json(work, "asset-minted.accepted.json");
const [, acceptedID] = await client.readContract({
  address: cfg.settlement,
  abi: json("contracts/out", "L1Settlement.sol/L1Settlement.json").abi,
  functionName: "readAcceptedRecord",
  args: [BigInt(accepted.height)],
});
assert.equal(acceptedID, accepted.acceptedID);
const upgrade = {
  address: admin,
  abi: adminABI,
  functionName: "upgradeAndCall",
  args: [proxy, implementation, "0x"],
};
assert.notEqual(account.address, upgradeOwner.address);
assert.equal(
  await client.readContract({ address: proxy, abi: previous.abi, functionName: "owner" }),
  account.address,
);
await assert.rejects(client.simulateContract({ ...upgrade, account }), (error) => {
  const revert = error.walk((e) => e.data?.errorName === "OwnableUnauthorizedAccount");
  return revert?.data?.args[0] === account.address;
});
// If inclusion is late, proofs in the intervening origins must fail closed.
while ((await client.getBlockNumber({ cacheTime: 0 })) + 1n < BigInt(ActivationBlock))
  await new Promise((resolve) => setTimeout(resolve, 1000));
const change = await receipt(await wallet.writeContract({ ...upgrade, account: upgradeOwner }));
assert.equal(
  await slotAddress(implementationSlot, change.blockNumber - 1n),
  getAddress(old.Account),
);
assert(change.blockNumber >= BigInt(ActivationBlock));
assert.equal(await slotAddress(implementationSlot, change.blockNumber), getAddress(implementation));
writeFileSync(
  join(work, role + "-upgrade.json"),
  stringifyProtocolJSON({
    acceptedID,
    proxy,
    admin,
    businessOwner: account.address,
    upgradeOwner: upgradeOwner.address,
    previous: old,
    implementation,
    newCodeHash,
    transactionHash: change.transactionHash,
    blockHash: change.blockHash,
    blockNumber: change.blockNumber,
  }),
);
