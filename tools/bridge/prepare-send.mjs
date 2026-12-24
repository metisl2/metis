// Quote the source contract and freeze its domain and tariff in one unsigned transaction.
import { readFileSync } from "node:fs";
import { createPublicClient, http, toHex } from "viem";
import { bridgeVersionV1 } from "@metisl2/sdk/bridge";
import { prepareAssetSend, prepareGenericSend } from "@metisl2/sdk/wallet";

const [routeFile, direction, ...params] = process.argv.slice(2);
const asset = params[0] === "asset";
if (!routeFile || !["e2m", "m2e"].includes(direction) || params.length !== (asset ? 6 : 3))
  throw Error(
    "usage: node tools/bridge/prepare-send.mjs ROUTE e2m|m2e TARGET DATA TARGET_GAS | asset COMMITMENT ACCOUNT AMOUNT RECIPIENT REFUND_RECIPIENT",
  );
const cfg = JSON.parse(readFileSync(routeFile));
const instance = cfg.outboxInstances[direction];
if (instance.bridgeVersion !== bridgeVersionV1) throw Error("unsupported bridge version");
const inbound = direction === "e2m";
const { SystemAddresses: system } = JSON.parse(
  readFileSync(new URL("../../spec/protocol/v1.json", import.meta.url)),
);
const outbox = inbound ? cfg.l1Hub : system.L2Outbox;
const client = createPublicClient({ transport: http(inbound ? cfg.l1RPC : cfg.l2RPC) });
const plan = asset
  ? await prepareAssetSend(client, {
      outbox,
      direction,
      registry: inbound ? cfg.l1Registry : system.L2AssetMappingRegistry,
      escrow: cfg.l1Escrow,
      domain: instance.domain,
      mappingCommitment: params[1],
      account: params[2],
      amount: BigInt(params[3]),
      recipient: params[4],
      refundRecipient: params[5],
    })
  : await prepareGenericSend(client, {
      outbox,
      target: params[0],
      data: params[1],
      domain: instance.domain,
      targetGas: BigInt(params[2]),
    });
const { domain, transaction } = plan;
if (instance.domain !== domain)
  throw Error("quoted source domain differs from approved deployment");
console.log(
  JSON.stringify({
    ...transaction,
    value: toHex(transaction.value),
    approval: plan.approval && { ...plan.approval, value: "0x0" },
  }),
);
