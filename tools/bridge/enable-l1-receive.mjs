// Exercise owner activation with a specific independently authenticated development record.
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createPublicClient, createWalletClient, defineChain, http } from "viem";
import { mnemonicToAccount } from "viem/accounts";
const [work, range = "fulu"] = process.argv.slice(2);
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
const account = mnemonicToAccount("test test test test test test test test test test test junk");
const client = createPublicClient({ chain, transport: http(el0) });
const wallet = createWalletClient({ chain, transport: http(el0), account });
const receiver = { address: suite.l1Dispatcher, abi: abi("L1BridgeDispatcher") };
const domain = suite.outboxInstances.m2e[0].domain;
const prepared = () =>
  client.readContract({ ...receiver, functionName: "receivePrepared", args: [domain] });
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
    functionName: "enableReceiving",
    args: [domain, BigInt(height), acceptedID],
  });
  const receipt = await client.waitForTransactionReceipt({ hash, pollingInterval: 500 });
  assert.equal(receipt.status, "success");
  assert.equal(await prepared(), true);
}
const events = await client.getContractEvents({
  ...receiver,
  eventName: "ReceivePrepared",
  args: { sourceDomain: domain, acceptedID },
  fromBlock: BigInt(suite.l1HubFromBlock ?? 0),
  toBlock: "latest",
  strict: true,
});
assert.equal(events.length, 1, "missing activation for the selected Accepted record");
const { transactionHash: transaction, blockHash: block } = events[0];
writeFileSync(
  join(work, "l1-receive.json"),
  JSON.stringify({ height, acceptedID, domain, transaction, block }),
);
