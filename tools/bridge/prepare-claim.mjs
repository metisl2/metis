// Build an unsigned fee claim for the owner visible at a specific, canonical block.
import { readFileSync } from "node:fs";
import { createPublicClient, http, isHash, isAddress } from "viem";
import { prepareFeeClaim } from "@metisl2/sdk/claim";
const [rpc, anchor, recipient, amount] = process.argv.slice(2);
if (
  !rpc ||
  !(anchor === "latest" || isHash(anchor)) ||
  !isAddress(recipient) ||
  (amount !== undefined && !/^\d+$/.test(amount))
)
  throw Error("usage: prepare-claim.mjs METIS_RPC BLOCK_HASH|latest RECIPIENT [AMOUNT_WEI]");
const system = JSON.parse(
  readFileSync(new URL("../../spec/protocol/v1.json", import.meta.url)),
).SystemAddresses;
const client = createPublicClient({ transport: http(rpc) });
const blockHash = anchor === "latest" ? (await client.getBlock()).hash : anchor;
const tx = await prepareFeeClaim(
  client,
  blockHash,
  system.L2FeeLedger,
  recipient,
  amount === undefined ? undefined : BigInt(amount),
);
console.log(JSON.stringify({ blockHash, ...tx, value: "0x0" }));
