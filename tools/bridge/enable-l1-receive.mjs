// Exercise owner activation with a specific independently authenticated development record.
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  encodeFunctionData,
  isAddressEqual,
  defineChain,
  http,
} from "viem";
import { bridgeOwner } from "./accounts.mjs";
const [work, range = "first"] = process.argv.slice(2);
const load = (path) => JSON.parse(readFileSync(path));
const { el0 } = load(join(work, "sources.json"));
const suite = load(join(work, "bridge.json"));
const { acceptedID, height } = load(join(work, range + ".accepted.json"));
const abi = (name) => load("contracts/out/" + name + ".sol/" + name + ".json").abi;
const chain = defineChain({
  id: 754157,
  name: "Bridge development",
  nativeCurrency: { name: "Ether", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [el0] } },
});
const { dispatcherOwner } = load(join(work, "bridge-deployment/plan.json")).config;
const account = bridgeOwner(dispatcherOwner);
const client = createPublicClient({ chain, transport: http(el0) });
const wallet = createWalletClient({ chain, transport: http(el0), account });
const receiver = { address: suite.l1Dispatcher, abi: abi("L1BridgeDispatcher") };
const domain = suite.outboxInstances.m2e.domain;
const prepared = () =>
  client.readContract({ ...receiver, functionName: "genericPrepared", args: [domain] });
if (!(await prepared())) {
  const [, stored] = await client.readContract({
    address: suite.settlement,
    abi: abi("L1Settlement"),
    functionName: "readAcceptedRecord",
    args: [BigInt(height)],
  });
  assert.equal(stored, acceptedID);
  const hash = await wallet.writeContract({
    ...receiver,
    functionName: "prepareGenericReceiving",
    args: [BigInt(height), acceptedID],
  });
  const receipt = await client.waitForTransactionReceipt({ hash, pollingInterval: 500 });
  assert.equal(receipt.status, "success");
  assert.equal(await prepared(), true);
}
const events = await client.getContractEvents({
  ...receiver,
  eventName: "GenericPrepared",
  args: { domain },
  fromBlock: BigInt(suite.l1HubFromBlock ?? 0),
  toBlock: "latest",
  strict: true,
});
assert.equal(events.length, 1, "missing activation for the selected Accepted record");
const { transactionHash: transaction, blockHash: block } = events[0];
// GenericPrepared binds the domain. The mined calldata also binds the selected Accepted record.
const tx = await client.getTransaction({ hash: transaction });
assert(isAddressEqual(tx.from, account.address), "activation signer changed");
assert(isAddressEqual(tx.to, suite.l1Dispatcher));
assert.equal(tx.blockHash, block);
assert.equal(
  tx.input,
  encodeFunctionData({
    abi: receiver.abi,
    functionName: "prepareGenericReceiving",
    args: [BigInt(height), acceptedID],
  }),
  "activation receipt is for another Accepted record",
);
writeFileSync(
  join(work, "l1-receive.json"),
  JSON.stringify({ height, acceptedID, domain, transaction, block }),
);
