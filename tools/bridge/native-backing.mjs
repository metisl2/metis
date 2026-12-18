import { verifiedCheckpoint, nativeAccepted } from "../da/native.mjs";
import { checkpointRecoveryCommand } from "../go-command.mjs";
import { bridgeSourceDomain, bridgeTreeSlot } from "@metisl2/sdk/bridge";
import { implementationSlot } from "../da/accepted-layout.mjs";
// Authenticate the initial native-asset backing before either endpoint prepares a mapping.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  encodeAbiParameters,
  http,
  keccak256,
  parseAbiParameters,
  parseGwei,
  toHex,
} from "viem";
import { parseProtocolJSON } from "../da/protocol-json.mjs";

const [work, endpoint, kind, artifacts = "contracts/out"] = process.argv.slice(2);
assert(
  work && endpoint && ["eth", "metis"].includes(kind),
  "usage: native-backing.mjs WORK L2_RPC|--offline eth|metis [ARTIFACTS]",
);
const path = (...p) => join(work, ...p);
const load = (file) => parseProtocolJSON(readFileSync(file));
const save = (name, value) => writeFileSync(path(name), JSON.stringify(value));
const cfg = load(path("bridge.json")),
  m = load(path("source/manifest.json")),
  a = load("genesis/profile.json").SystemAddresses;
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
const { acceptedID } = load(path("asset-bootstrap.accepted.json"));
const checkpoint =
  endpoint === "--offline"
    ? load(path("native-backing.json")).checkpoint
    : verifiedCheckpoint(work, acceptedID);
if (endpoint === "--offline") nativeAccepted(work, acceptedID, checkpoint);
const ev = path("accepted-finality", acceptedID + "." + checkpoint + ".evidence.json");
const l1Hash = keccak256(load(ev).History.ExecutionRLP);
const { Post } = load(path("asset-bootstrap.inputs.json"));
const l2Hash = Post.ExecutionHash;
const factory = "0x4e59b44847b379578588920cA78FbF26c0B4956C";
const authority = load(path("source/authority.json"));
const b = m.GenericBridge;
const treeKey = (id) =>
  bridgeTreeSlot(
    bridgeSourceDomain({
      sourceChainId: BigInt(b.L1ChainID),
      sourceNetworkInstanceId: authority.genesis,
      targetChainId: BigInt(m.ChainID),
      targetNetworkInstanceId: m.Instance,
      outboxInstanceId: id,
      messageVersion: 1,
      commitmentVersion: 1,
      direction: 0,
    }),
  );
const trees = [[treeKey(b.L1OutboxInstance), BigInt(b.EpochCapacity)]];
if (b.L1Transition?.ActivationBlock)
  trees.push([treeKey(b.L1Transition.SuccessorInstance), BigInt(b.L1Transition.SuccessorCapacity)]);
const escrowFee = at("L1BridgeEscrow", "totalLockedFeeWei");
const earned = at("L2FeeLedger", "totalEarnedETHWei"),
  claimed = at("L2FeeLedger", "totalClaimedETHWei");
const ethSupply = at("L2BridgeETH", "_totalSupply");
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
const onL1 = [
  [factory, []],
  [cfg.nativeTransfer, []],
  [cfg.l1Escrow, [escrowFee]],
  [m.GenericBridge.Hub.Proxy.Account, [...trees.map(([key]) => key), implementationSlot]],
  [m.GenericBridge.Hub.Implementation.Account, []],
  [m.GenericBridge.L1METISToken, [tokenSupply, balance]],
];
const onL2 = [
  [factory, []],
  [cfg.nativeTransfer, []],
  [a.L2NativeReserve, []],
  [a.L2ETH, [ethSupply]],
  [a.L2FeeLedger, [earned, claimed]],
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
  const HubImplementation = m.GenericBridge.Hub.Implementation.Account;
  const HubCode = await l1.request({
    method: "eth_getCode",
    params: [HubImplementation, { blockHash: l1Hash, requireCanonical: true }],
  });
  save(filename, { L1, L2, HubImplementation, HubCode });
}
const cut = parseProtocolJSON(
  execFileSync(
    ...checkpointRecoveryCommand([
      "verify-accepted",
      "--checkpoint-id",
      checkpoint,
      "--registration",
      path("accepted-finality", checkpoint + ".registration.json"),
      "--preset",
      authority.preset ?? "mainnet",
      "--gloas-epoch",
      String(authority.gloasEpoch),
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
const hub = byAddress(cut.L1, m.GenericBridge.Hub.Proxy.Account);
assert.equal(hub.CodeHash, m.GenericBridge.Hub.Proxy.CodeHash);
assert.equal(
  BigInt(hub.Words[implementationSlot]),
  BigInt(m.GenericBridge.Hub.Implementation.Account),
);
assert.equal(
  byAddress(cut.L1, m.GenericBridge.Hub.Implementation.Account).CodeHash,
  m.GenericBridge.Hub.Implementation.CodeHash,
);
assert.equal(BigInt(cut.Escrow), BigInt(cfg.l1Escrow), "historical Hub custody differs");
const escrow = byAddress(cut.L1, cfg.l1Escrow);
const uint = (acct, key) => BigInt(acct.Words[key]);
for (const [key, capacity] of trees) {
  const word = uint(hub, key);
  assert.equal(BigInt.asUintN(64, word), capacity, "L1 Outbox capacity");
  assert.equal(BigInt.asUintN(64, word >> 64n), 0n, "in-flight L1 messages");
}
assert.equal(uint(escrow, escrowFee), 0n, "existing fee locks");
const ledger = byAddress(cut.L2, a.L2FeeLedger);
assert.equal(uint(ledger, earned), 0n);
assert.equal(uint(ledger, claimed), 0n);
assert.equal(uint(byAddress(cut.L2, a.L2ETH), ethSupply), 0n);
const report = {
  kind,
  acceptedID,
  checkpoint,
  l1Hash,
  l2Hash,
  genesis: approved.GenesisBlockID,
  escrowETHWei: escrow.BalanceWei,
};
if (kind === "metis") {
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
