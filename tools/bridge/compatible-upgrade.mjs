// Local acceptance only. Replay each audited creation call at a fresh address
// and exercise the existing ProxyAdmin, without changing the chain manifest.
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createWalletClient, http, keccak256, parseAbi, parseEventLogs } from "viem";
import { deployer, upgradeOwner, prover } from "./accounts.mjs";
import { stringifyProtocolJSON } from "../da/protocol-json.mjs";

const adminABI = parseAbi([
  "function owner() view returns (address)",
  "function upgradeAndCall(address,address,bytes)",
  "error OwnableUnauthorizedAccount(address)",
  "event Upgraded(address indexed implementation)",
]);

export async function compatibleUpgrade(work, client, rpc, name, approved, state) {
  const suite = name === "Dispatcher" || name === "Hub" ? "bridge" : "settlement";
  const { contracts } = JSON.parse(readFileSync(join(work, suite + "-deployment/addresses.json")));
  const proxy = contracts[name];
  const implementation = contracts[name + "Implementation"];
  const { admin, address } = proxy;
  assert.equal(client.chain.id, 754157);
  assert.equal(address.toLowerCase(), approved.Account.toLowerCase());
  assert.equal(keccak256(await client.getCode({ address })), approved.CodeHash);
  assert.equal(proxy.implementation, implementation.address);
  assert.equal(
    await client.readContract({ address: admin, abi: adminABI, functionName: "owner" }),
    upgradeOwner.address,
  );
  assert.notEqual(deployer.address, upgradeOwner.address);
  const before = await state();
  const original = await client.getTransaction({ hash: implementation.transactionHash });
  assert.equal(original.to, null);
  assert.equal(keccak256(original.input), implementation.initCodeHash);
  const wait = async (promise) => {
    const receipt = await client.waitForTransactionReceipt({
      hash: await promise,
      pollingInterval: 500,
    });
    assert.equal(receipt.status, "success");
    return receipt;
  };
  const wallet = createWalletClient({ chain: client.chain, transport: http(rpc) });
  const deployed = await wait(wallet.sendTransaction({ account: deployer, data: original.input }));
  const next = deployed.contractAddress;
  assert.ok(next && next.toLowerCase() !== implementation.address.toLowerCase());
  assert.equal(
    keccak256(await client.getCode({ address: next, blockNumber: deployed.blockNumber })),
    implementation.codeHash,
  );
  const request = {
    address: admin,
    abi: adminABI,
    functionName: "upgradeAndCall",
    args: [address, next, "0x"],
  };
  for (const account of [deployer, prover]) {
    await assert.rejects(
      client.simulateContract({ ...request, account }),
      (error) =>
        error.walk((e) => e.data?.errorName === "OwnableUnauthorizedAccount")?.data.args[0] ===
        account.address,
    );
  }
  const receipt = await wait(wallet.writeContract({ ...request, account: upgradeOwner }));
  assert.equal(receipt.from.toLowerCase(), upgradeOwner.address.toLowerCase());
  const events = parseEventLogs({
    abi: adminABI,
    eventName: "Upgraded",
    strict: true,
    logs: receipt.logs.filter((log) => log.address.toLowerCase() === address.toLowerCase()),
  });
  assert.equal(events.length, 1);
  assert.equal(events[0].args.implementation.toLowerCase(), next.toLowerCase());
  assert.equal(
    keccak256(await client.getCode({ address, blockNumber: receipt.blockNumber })),
    approved.CodeHash,
  );
  assert.deepEqual(await state(), before);
  writeFileSync(
    join(work, "upgrade-" + name + ".json"),
    stringifyProtocolJSON({
      address,
      admin,
      upgradeOwner: upgradeOwner.address,
      deniedOwner: deployer.address,
      previous: implementation.address,
      next,
      proxyCodeHash: approved.CodeHash,
      implementationCodeHash: implementation.codeHash,
      creation: deployed.transactionHash,
      upgrade: receipt.transactionHash,
      block: receipt.blockHash,
      number: receipt.blockNumber,
      preserved: before,
    }),
  );
  return receipt;
}
