// Append a real Generic source message. Keep each receipt so the two authenticated roots can be reproduced.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  http,
  encodeFunctionData,
  parseEventLogs,
} from "viem";
import { businessOwner } from "./accounts.mjs";
const [work, out] = process.argv.slice(2);
const read = (p) => JSON.parse(readFileSync(p));
const m = read(join(work, "source/manifest.json")),
  sources = read(join(work, "sources.json"));
const chain = defineChain({
  id: m.GenericBridge.L1ChainID,
  name: "Development",
  nativeCurrency: { name: "Ether", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [sources.el0] } },
});
const l1 = createPublicClient({ chain, transport: http(sources.el1) });
const wallet = createWalletClient({ chain, transport: http(sources.el0), account: businessOwner });
const target = read("spec/protocol/v1.json").SystemAddresses.L1Origin;
const data = encodeFunctionData({
  abi: read("contracts/out/L1Origin.sol/L1Origin.json").abi,
  functionName: "latest",
});
const call = JSON.parse(
  execFileSync("node", [
    "tools/bridge/prepare-send.mjs",
    join(work, "wallet-route.json"),
    "e2m",
    target,
    data,
    String(
      await l1.readContract({
        address: m.GenericBridge.Hub.Account,
        abi: read("contracts/out/L1BridgeHub.sol/L1BridgeHub.json").abi,
        functionName: "maxTargetGas",
      }),
    ),
  ]),
);
const hash = await wallet.sendTransaction({
  to: call.to,
  data: call.data,
  value: BigInt(call.value),
});
const receipt = await l1.waitForTransactionReceipt({ hash, pollingInterval: 250 });
assert.equal(receipt.status, "success");
const [event] = parseEventLogs({
  abi: read("contracts/out/L1BridgeHub.sol/L1BridgeHub.json").abi,
  eventName: "MessageAppended",
  logs: receipt.logs,
});
writeFileSync(
  out,
  JSON.stringify({
    hash,
    number: Number(receipt.blockNumber),
    block: receipt.blockHash,
    nonce: Number(event.args.sourceNonce),
    message: event.args.messageID,
  }),
);
