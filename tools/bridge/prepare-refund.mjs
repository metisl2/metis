// Build a permissionless source refund using the selected Accepted record or Applied L1Origin.
import { readFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { createPublicClient, http, isHash } from "viem";
import { prepareRefund } from "@metisl2/sdk/refund";

const [routePath, direction, messageID, anchor, arg5, arg6] = process.argv.slice(2);
const inbound = direction === "e2m",
  indexDir = inbound ? arg6 : arg5;
if (
  !routePath ||
  !(inbound || direction === "m2e") ||
  !isHash(messageID) ||
  (inbound ? !/^\d+$/.test(anchor) || !isHash(arg5) : !isHash(anchor))
)
  throw Error(
    "usage: prepare-refund.mjs ROUTE e2m MESSAGE_ID HEIGHT ACCEPTED_ID | ROUTE m2e MESSAGE_ID ORIGIN_ID",
  );
const cfg = JSON.parse(readFileSync(routePath));
const system = JSON.parse(
  readFileSync(new URL("../../spec/protocol/v1.json", import.meta.url)),
).SystemAddresses;
const l1 = createPublicClient({ transport: http(cfg.l1RPC) }),
  l2 = createPublicClient({ transport: http(cfg.l2RPC) });
const candidate = indexDir
  ? async () =>
      JSON.parse(
        execFileSync(
          "go",
          [
            "run",
            "./cmd/metis-executor",
            "refund-candidate",
            "--db",
            indexDir,
            "--message-id",
            messageID,
          ],
          { encoding: "utf8" },
        ),
      )
  : undefined;
const plan = await prepareRefund(
  {
    direction,
    source: inbound ? l1 : l2,
    target: inbound ? l2 : l1,
    sourceDispatcher: inbound ? cfg.l1Dispatcher : system.L2BridgeDispatcher,
    targetDispatcher: inbound ? system.L2BridgeDispatcher : cfg.l1Dispatcher,
    sourceDomain: cfg.outboxInstances[direction].domain,
    sourceOutbox: inbound ? cfg.l1Hub : system.L2Outbox,
    settlement: cfg.settlement,
    l1Origin: system.L1Origin,
    sourceFromBlock: BigInt((inbound ? cfg.l1HubFromBlock : cfg.l2GenesisBlock) ?? 0),
    targetFromBlock: BigInt((inbound ? cfg.l2GenesisBlock : cfg.l1DispatcherFromBlock) ?? 0),
  },
  messageID,
  inbound ? { height: BigInt(anchor), acceptedID: arg5 } : { originID: anchor },
  candidate,
);
if (plan.status === "eligible") {
  const { transaction, status, messageID, recipient } = plan;
  console.log(
    JSON.stringify({
      status,
      messageID,
      recipient,
      amount: String(plan.amount),
      ...transaction,
      value: "0x0",
    }),
  );
} else console.log(JSON.stringify(plan));
