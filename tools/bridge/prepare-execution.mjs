// Build one unsigned execution or cancellation using authenticated source history.
import { readFileSync } from "node:fs";
import { createPublicClient, http, isHash, isAddress } from "viem";
import { prepareFromHistory } from "@metisl2/sdk/delivery";

const [file, direction, position, reference, ...rest] = process.argv.slice(2);
const inbound = direction === "e2m",
  cached = reference === "cached";
if (
  !file ||
  !["e2m", "m2e"].includes(direction) ||
  !/^\d+$/.test(position) ||
  !(cached || (inbound ? isHash(reference) : /^\d+$/.test(reference)))
)
  throw Error(
    "usage: prepare-execution.mjs ROUTE e2m|m2e NONCE (ORIGIN_ID | HEIGHT ACCEPTED_ID | cached BLOCK_HASH) [--gas-floor GAS | --cancel RECIPIENT] [--require-all]",
  );
const cfg = JSON.parse(readFileSync(file));
const system = JSON.parse(
  readFileSync(new URL("../../spec/protocol/v1.json", import.meta.url)),
).SystemAddresses;
const instance = cfg.outboxInstances[direction];
if (instance.bridgeVersion !== 1) throw Error("unsupported bridge version");
const anchor = cached
  ? { cachedBlockHash: rest.shift() }
  : inbound
    ? { originID: reference }
    : { height: BigInt(reference), acceptedID: rest.shift() };
if (
  (cached && !isHash(anchor.cachedBlockHash)) ||
  (!cached && !inbound && !isHash(anchor.acceptedID))
)
  throw Error("invalid delivery anchor");
const options = { anchor };
while (rest.length) {
  const key = rest.shift();
  if (key === "--gas-floor") options.gasFloor = BigInt(rest.shift());
  else if (key === "--cancel") {
    options.cancel = true;
    options.account = rest.shift();
  } else if (key === "--require-all") options.requireAll = true;
  else throw Error("unknown delivery option");
}
if (
  options.cancel &&
  (!isAddress(options.account) || options.gasFloor !== undefined || options.requireAll)
)
  throw Error("cancellation requires a recipient and no delivery options");
const l1 = createPublicClient({ transport: http(cfg.l1RPC) }),
  l2 = createPublicClient({ transport: http(cfg.l2RPC) });
const { transaction, identity } = await prepareFromHistory(
  {
    source: inbound ? l1 : l2,
    target: inbound ? l2 : l1,
    direction,
    domain: instance.domain,
    capacity: BigInt(cfg.epochCapacity),
    outbox: inbound ? cfg.l1Hub : system.L2Outbox,
    dispatcher: inbound ? system.L2BridgeDispatcher : cfg.l1Dispatcher,
    settlement: cfg.settlement,
    l1Origin: system.L1Origin,
    fromBlock: BigInt((inbound ? cfg.l1HubFromBlock : cfg.l2GenesisBlock) ?? 0),
  },
  BigInt(position),
  options,
);
console.log(
  JSON.stringify({
    ...transaction,
    value: "0x0",
    root: identity.root,
    count: String(identity.rootGlobalCount),
  }),
);
