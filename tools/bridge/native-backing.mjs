import { implementationSlot } from "../deployment/l1.mjs";
import { archiveLogs, events, appliedOrigin } from "./accounting-history.mjs";
import { verifiedCheckpoint, nativeAccepted } from "../da/native.mjs";
import { historyRules, checkpointRuleFlags } from "../genesis/checkpoint.mjs";
import { checkpointRecoveryCommand } from "../go-command.mjs";
import { outboxRootSlot } from "@metisl2/sdk/outbox-opening";
import { bridgeSourceDomain, bridgeTreeSlot } from "@metisl2/sdk/bridge";
// Authenticate the initial native-asset backing before either endpoint prepares a mapping.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  encodeAbiParameters,
  fromRlp,
  http,
  keccak256,
  parseAbiParameters,
  parseGwei,
  toHex,
} from "viem";
import { parseProtocolJSON } from "../da/protocol-json.mjs";

const [work, endpoint, kind, artifacts = "contracts/out"] = process.argv.slice(2);
assert(
  work && endpoint && ["eth", "metis", "asset", "generic"].includes(kind),
  "usage: native-backing.mjs WORK L2_RPC|--offline eth|metis|asset|generic [ARTIFACTS]",
);
const path = (...p) => join(work, ...p);
const load = (file) => parseProtocolJSON(readFileSync(file));
const save = (name, value) => writeFileSync(path(name), JSON.stringify(value));
const cfg = load(path("bridge.json")),
  m = load(path("source/manifest.json")),
  a = load("spec/protocol/v1.json").SystemAddresses;
const approved = load(path("source/commitments.json"));
const hashes = parseProtocolJSON(
  execFileSync("go", [
    "run",
    "./cmd/metis-node",
    "genesis",
    "inspect",
    "code-hashes",
    "--artifacts",
    artifacts,
    "--network",
    path("source"),
  ]),
);
const byAddress = (items, address) => {
  const entry = Object.entries(items).find(
    ([addr]) => addr.toLowerCase() === address.toLowerCase(),
  );
  assert(entry, "missing approved account " + address);
  return entry[1];
};
const artifact = (name) => load(join(artifacts, name + ".sol", name + ".json"));
const slot = (value) => toHex(value, { size: 32 });
const at = (name, label) => {
  const v = artifact(name).storageLayout.storage.find((field) => field.label === label);
  assert(v, name + "." + label);
  return slot(BigInt(v.slot));
};
const range = kind === "generic" ? "first" : "asset-bootstrap";
const { acceptedID } = load(path(range + ".accepted.json"));
const checkpoint =
  endpoint === "--offline"
    ? load(path("native-backing.json")).checkpoint
    : verifiedCheckpoint(work, acceptedID);
if (endpoint === "--offline") nativeAccepted(work, acceptedID, checkpoint);
const ev = path("accepted-finality", acceptedID + "." + checkpoint + ".evidence.json");
const l1RLP = load(ev).History.ExecutionRLP,
  l1Hash = keccak256(l1RLP),
  l1Height = BigInt(fromRlp(l1RLP)[8]);
const { Post } = load(path(range + ".inputs.json"));
const l2Hash = Post.ExecutionHash;
const factory = "0x4e59b44847b379578588920cA78FbF26c0B4956C";
const authority = load(path("source/authority.json"));
const b = m.GenericBridge;
const domain = bridgeSourceDomain({
  sourceChainId: BigInt(b.L1ChainID),
  sourceNetworkInstanceId: authority.genesis,
  targetChainId: BigInt(m.ChainID),
  targetNetworkInstanceId: m.Instance,
  outboxInstanceId: b.L1OutboxInstanceID,
  bridgeVersion: b.L1BridgeVersion,
  direction: 0,
});
const treeKey = bridgeTreeSlot(domain),
  root = outboxRootSlot(domain, 0n);
const generic = keccak256(
  encodeAbiParameters(parseAbiParameters("bytes32,uint256"), [
    domain,
    BigInt(at("L1BridgeHub", "genericEnabled")),
  ]),
);
const latest = at("L1Settlement", "latestAcceptedHeight");
const bootstrap = at("L2Outbox", "bootstrap");
const ethSupply = at("L2ETH", "_totalSupply");
const tokenSupply = at("DevelopmentMETIS", "_totalSupply");
const balance = keccak256(
  encodeAbiParameters(parseAbiParameters("address,uint256"), [
    cfg.l1Escrow,
    BigInt(at("DevelopmentMETIS", "_balances")),
  ]),
);
const request = async (client, hash, rows) =>
  Object.fromEntries(
    await Promise.all(
      rows.map(async ([address, keys]) => [
        address,
        await client.request({
          method: "eth_getProof",
          params: [address, keys, { blockHash: hash, requireCanonical: true }],
        }),
      ]),
    ),
  );
const { contracts } = load(path("bridge-deployment", "addresses.json"));
const proxies = [
  ["HistoryRegistry", b.HistoryRegistry, []],
  ["Settlement", b.Settlement, [latest]],
  ["Hub", b.Hub, [treeKey, root, generic]],
  ["Registry", b.Registry, []],
  ["Dispatcher", b.Receiver, []],
  ["Escrow", b.Escrow, []],
];
const onL1 = [
  [factory, []],
  [cfg.nativeTransfer, []],
  ...proxies.flatMap(([name, binding, keys]) => [
    [binding.Account, [implementationSlot, ...keys]],
    [contracts[name + "Implementation"].address, []],
  ]),
  [m.GenericBridge.L1METISToken, [tokenSupply, balance]],
];
const onL2 = [
  [factory, []],
  [cfg.nativeTransfer, []],
  [a.L2NativeReserve, []],
  [a.L2ETH, [ethSupply]],
  [a.L2Outbox, [bootstrap]],
  [a.L2BridgeDispatcher, []],
  [a.L2AssetMappingRegistry, []],
  [a.L2OperationsVault, []],
  [a.L2CallerFactory, []],
  [
    a.L1Origin,
    [
      slot(0n),
      slot(1n),
      ...Array.from({ length: 16 }, (_, i) => [
        slot(2n + 4n * BigInt(i)),
        slot(3n + 4n * BigInt(i)),
      ]).flat(),
    ],
  ],
];
const filename = "native-backing.openings.json";
if (endpoint !== "--offline") {
  const l1 = createPublicClient({ transport: http(load(path("sources.json")).el1) });
  const l2 = createPublicClient({ transport: http(endpoint) });
  assert.equal(
    (await l2.getBlock({ blockNumber: BigInt(m.ExecutionGenesisHeight ?? 0) })).hash,
    approved.ExecutionBlockHash,
  );
  const [L1, L2] = await Promise.all([request(l1, l1Hash, onL1), request(l2, l2Hash, onL2)]);
  save(filename, { L1, L2 });
}
const cut = parseProtocolJSON(
  execFileSync(
    ...checkpointRecoveryCommand([
      "verify-accepted",
      "--checkpoint-id",
      checkpoint,
      "--registration",
      path("accepted-finality", checkpoint + ".registration.json"),
      ...checkpointRuleFlags(
        historyRules(
          authority,
          authority.genesis,
          load(path("accepted-finality", checkpoint + ".registration.json")).HistoryVersion,
        ),
      ),
      "--accounts",
      path(filename),
      "--route",
      path("route.json"),
      "--accepted-id",
      acceptedID,
      "--accepted-evidence",
      ev,
    ]),
  ),
);
assert.equal(cut.L1Hash, l1Hash);
assert.equal(cut.ExecutionHash, l2Hash);
assert.equal(cut.Outbox.present, false);
for (const [address] of onL2)
  assert.equal(byAddress(cut.L2, address).CodeHash, byAddress(hashes, address));
for (const address of [factory, cfg.nativeTransfer])
  assert.equal(byAddress(cut.L1, address).CodeHash, byAddress(hashes, address));
for (const [name, binding] of proxies) {
  const proxy = byAddress(cut.L1, binding.Account);
  const implementation = contracts[name + "Implementation"];
  assert.equal(BigInt(contracts[name].address), BigInt(binding.Account), name + " deployment");
  assert.equal(proxy.CodeHash, binding.CodeHash, name + " proxy runtime");
  assert.equal(
    BigInt(proxy.Words[implementationSlot]),
    BigInt(implementation.address),
    name + " opening implementation",
  );
  assert.equal(
    byAddress(cut.L1, implementation.address).CodeHash,
    implementation.codeHash,
    name + " implementation runtime",
  );
}
const hub = byAddress(cut.L1, b.Hub.Account);
assert.equal(BigInt(b.Escrow.Account), BigInt(cfg.l1Escrow), "historical custody differs");
const escrow = byAddress(cut.L1, b.Escrow.Account);
const uint = (acct, key) => BigInt(acct.Words[key]);
assert.equal(BigInt(cut.E), BigInt(Post.E));
assert(BigInt(cut.E) > BigInt(m.ExecutionGenesisHeight ?? 0), "no execution after Genesis");
assert.equal(
  uint(byAddress(cut.L1, b.Settlement.Account), latest),
  BigInt(cut.H),
  "Accepted is not latest at Ethereum cut",
);
assert.equal(uint(hub, treeKey), BigInt(b.EpochCapacity), "nonempty L1 Outbox");
assert.equal(uint(hub, root), 0n, "nonzero empty root");
assert.equal(uint(hub, generic), 0n, "Generic path already active");
const boot = uint(byAddress(cut.L2, a.L2Outbox), bootstrap);
assert(boot === 0n || boot >> 64n === 1n, "Metis already enabled sending");
const applied = appliedOrigin((key) => byAddress(cut.L2, a.L1Origin).Words[key], authority.genesis);
const start = load(path("source/evidence.json")).header;
const from =
  BigInt(start.number) < BigInt(cfg.l1HubFromBlock)
    ? BigInt(start.number)
    : BigInt(cfg.l1HubFromBlock);
const logs = archiveLogs({
  endpoint: endpoint === "--offline" ? "--offline" : load(path("sources.json")).el1,
  archive: path("native-backing.receipts.json.gz"),
  head: l1Hash,
  height: l1Height,
  from,
  contracts: [b.Hub.Account],
  anchors: [start, applied],
});
for (const name of ["SendRouteChanged", "GenericEnabled", "MessageAppended"])
  assert.equal(
    events(logs, b.Hub.Account, artifact("L1BridgeHub").abi, name).length,
    0,
    "Ethereum already enabled sending",
  );

assert.equal(uint(byAddress(cut.L2, a.L2ETH), ethSupply), 0n);
const report = {
  kind,
  applied,
  acceptedID,
  checkpoint,
  l1Hash,
  l2Hash,
  genesis: approved.GenesisBlockID,
  height: String(cut.H),
  executionHeight: String(cut.E),
  escrowETHWei: escrow.BalanceWei,
};
{
  const token = byAddress(cut.L1, m.GenericBridge.L1METISToken);
  assert.equal(
    token.CodeHash,
    keccak256(artifact("DevelopmentMETIS").deployedBytecode.object),
    "fixed issuance runtime",
  );
  const r0 = parseGwei(String(m.ReserveGwei)),
    u0 = parseGwei(String(m.SupplyGwei)) - r0;
  const actual = BigInt(byAddress(cut.L2, a.L2NativeReserve).BalanceWei);
  const supply = uint(token, tokenSupply),
    backing = uint(token, balance);
  assert.equal(actual, r0, "reserve changed before native activation");
  assert.equal(supply, r0, "L1 issuance differs from initial L2 reserve");
  assert(backing >= u0, "initial METIS escrow cannot redeem outside circulation");
  Object.assign(report, {
    reserveWei: String(actual),
    outsideWei: String(u0),
    issuanceWei: String(supply),
    backingWei: String(backing),
  });
}
if (endpoint === "--offline") console.log(JSON.stringify(report));
else save("native-backing.json", report);
