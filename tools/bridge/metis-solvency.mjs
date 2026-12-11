// Reconstruct a fresh-domain accounting cut from finalized Ethereum and installed Metis history.
import { checkpointRecoveryCommand } from "../go-command.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  bytesToHex,
  concatHex,
  createPublicClient,
  decodeAbiParameters,
  encodeAbiParameters,
  encodeDeployData,
  fromRlp,
  getContractAddress,
  hexToBytes,
  http,
  keccak256,
  parseAbiParameters,
  parseGwei,
  stringToHex,
  toHex,
  zeroHash,
} from "viem";
import {
  bridgeEnvelope,
  bridgeLeaf,
  bridgeMessageID,
  bridgeSourceDomain,
  bridgeTreeSlot,
} from "@metisl2/sdk/bridge";
import { outboxRootSlot } from "@metisl2/sdk/outbox-opening";
import { implementationSlot } from "../da/accepted-layout.mjs";
import { parseProtocolJSON } from "../da/protocol-json.mjs";

const [work, endpoint, name, archive, registeredID] = process.argv.slice(2);
assert(
  archive,
  "usage: metis-solvency.mjs WORK L2_RPC|--offline RANGE SNAPSHOT_ARCHIVE_DIR [REGISTERED_CHECKPOINT_ID]",
);
const file = (...items) => join(work, ...items);
const read = (p) => parseProtocolJSON(readFileSync(p));
const cfg = read(file("bridge.json")),
  manifest = read(file("source/manifest.json")),
  authority = read(file("source/authority.json")),
  b = manifest.GenericBridge,
  system = read("genesis/profile.json").SystemAddresses;
const route = read(file("route.json"));
assert.equal(route.address.toLowerCase(), b.Settlement.Proxy.Account.toLowerCase());
assert.equal(route.proxyCodeHash, b.Settlement.Proxy.CodeHash);
assert.equal(route.implementation.toLowerCase(), b.Settlement.Implementation.Account.toLowerCase());
assert.equal(route.implementationCodeHash, b.Settlement.Implementation.CodeHash);
assert.equal(route.instance, b.SettlementInstance);
assert.equal(route.settlementProfile, b.SettlementProfile);
assert.equal(route.network, manifest.Instance);
const art = (n) => read("contracts/out/" + n + ".sol/" + n + ".json");
const layout = (n, field) =>
  BigInt(art(n).storageLayout.storage.find((x) => x.label === field).slot);
const word = (n) => toHex(n, { size: 32 });
const hash = (types, args) => keccak256(encodeAbiParameters(parseAbiParameters(types), args));
const tag = (n) => keccak256(stringToHex("METIS_" + n + "_V1"));
const pair = (l, r) => keccak256(concatHex([l, r]));
const { acceptedID } = read(file(name + ".accepted.json"));
const { checkpoint } =
  endpoint === "--offline"
    ? read(file(name + ".solvency-openings.json"))
    : read(file("accepted-finality", acceptedID + ".authentication.json"));
if (endpoint === "--offline") {
  assert.equal(
    checkpoint,
    registeredID,
    "independently registered checkpoint required for offline cut",
  );
} else {
  const receipt = parseProtocolJSON(
    execFileSync("go", [
      "run",
      "./cmd/metis-executor",
      "proof",
      "verify-registration",
      "--work",
      work,
      "--checkpoint-id",
      checkpoint,
    ]),
  );
  assert.equal(receipt.Checkpoint, checkpoint);
}
const reg = file("accepted-finality", checkpoint + ".registration.json");
const evidence = file("accepted-finality", acceptedID + "." + checkpoint + ".evidence.json");
const l1RLP = read(evidence).History.ExecutionRLP,
  l1Hash = keccak256(l1RLP),
  l1Height = BigInt(fromRlp(l1RLP)[8]);
const scratch = mkdtempSync(join(tmpdir(), "metis-solvency-"));
let snapshot;
try {
  const out = join(scratch, "snapshot.json");
  // Export replays the installed state and verifies each head field against the specific Accepted.
  execFileSync(
    join(archive, "..", "metis-node"),
    [
      "snapshot",
      "--datadir",
      archive,
      "export",
      "--route",
      file("route.json"),
      "--checkpoint-id",
      checkpoint,
      "--accepted-id",
      acceptedID,
      "--registration",
      reg,
      "--accepted-evidence",
      evidence,
      out,
    ],
    { stdio: ["ignore", "ignore", "inherit"] },
  );
  snapshot = read(out);
} finally {
  rmSync(scratch, { recursive: true, force: true });
}
const head = snapshot.Headers[0],
  l2Hash = head.hash;
const asset = hash("bytes32,bytes32,uint8,address", [
  tag("ASSET_ID"),
  authority.genesis,
  3,
  b.L1METISToken,
]);
const source =
  snapshot.Sources?.at(-1)?.Evidence.header ?? read(file("source/evidence.json")).header;
assert(BigInt(source.number) <= l1Height, "Metis source projection is ahead of the Ethereum cut");
if (BigInt(source.number) === l1Height) assert.equal(source.hash, l1Hash);
const abi = art("L1BridgeHub").abi;
const outboxes = [b.Hub.Proxy.Account, system.L2Outbox];
const dispatchers = [b.Receiver.Proxy.Account, system.L2BridgeDispatcher];
const slots = new Map();
const need = (addr, key) => {
  if (!slots.has(addr)) slots.set(addr, new Set());
  slots.get(addr).add(key);
};
const start = b.Hub.Implementation.Account,
  receiverImpl = b.Receiver.Implementation.Account;
for (const p of [b.Hub.Proxy.Account, b.Receiver.Proxy.Account]) need(p, implementationSlot);
slots.set(start, new Set());
slots.set(receiverImpl, new Set());
const latest = word(layout("L1Settlement", "latestAcceptedHeight"));
need(b.Settlement.Proxy.Account, latest);
const token = b.L1METISToken,
  escrow = cfg.l1Escrow;
const custodyArtifact = art("L1BridgeEscrow");
const EscrowCreation = encodeDeployData({
  abi: custodyArtifact.abi,
  bytecode: custodyArtifact.bytecode.object,
  args: [outboxes[0], dispatchers[0], token],
});
need(escrow, implementationSlot);
const backingSlot = hash("address,uint256", [escrow, layout("DevelopmentMETIS", "_balances")]);
need(token, backingSlot);
const wires = file(name + ".solvency-envelopes.json"),
  openings = file(name + ".solvency-openings.json");
let raw;
if (endpoint === "--offline") raw = read(wires);
else {
  const l1 = createPublicClient({ transport: http(read(file("sources.json")).el1) }),
    l2 = createPublicClient({ transport: http(endpoint) });
  raw = await Promise.all(
    [l1, l2].map(async (client, i) => {
      const wires = [];
      const end = i === 0 ? l1Height : BigInt(head.number);
      for (
        let from =
          i === 0 ? BigInt(cfg.l1HubFromBlock) : BigInt(manifest.ExecutionGenesisHeight ?? 0);
        from <= end;
        from += 1024n
      ) {
        const to = from + 1023n;
        const logs = await client.getContractEvents({
          address: outboxes[i],
          abi,
          eventName: "MessageAppended",
          fromBlock: from,
          toBlock: to < end ? to : end,
          strict: true,
        });
        for (const log of logs) wires.push(log.args.envelope);
      }
      return wires;
    }),
  );
  writeFileSync(wires, JSON.stringify(raw));
}
const paidSlots = ["L1BridgeDispatcher", "L2BridgeDispatcher"].map((name) =>
  layout(name, "refundPaid"),
);
const messages = [],
  trees = [];
for (const direction of [0, 1]) {
  const L1 = direction === 0;
  const instance = L1 ? b.L1OutboxInstance : b.L2OutboxInstance,
    transition = L1 ? b.L1Transition : b.L2Transition;
  const domains = [[instance, BigInt(b.EpochCapacity)]];
  if (transition?.ActivationBlock)
    domains.push([transition.SuccessorInstance, BigInt(transition.SuccessorCapacity)]);
  for (const [id, capacity] of domains) {
    const domain = bridgeSourceDomain({
      sourceChainId: BigInt(L1 ? b.L1ChainID : manifest.ChainID),
      sourceNetworkInstanceId: L1 ? authority.genesis : manifest.Instance,
      targetChainId: BigInt(L1 ? manifest.ChainID : b.L1ChainID),
      targetNetworkInstanceId: L1 ? manifest.Instance : authority.genesis,
      outboxInstanceId: id,
      messageVersion: 1,
      commitmentVersion: 1,
      direction,
    });
    const group = raw[direction].filter((wire) => bridgeEnvelope(wire)[0] === domain);
    const base = bridgeTreeSlot(domain),
      empty = word(BigInt(base) + 1n);
    const roots = [];
    for (let nonce = 0; nonce < group.length; nonce++) {
      const wire = group[nonce],
        [, n, , kind, , payload] = bridgeEnvelope(wire);
      assert.equal(n, BigInt(nonce), "gap in source envelope history");
      if (kind === 1) {
        const [assetID, , assetDirection, amount] = decodeAbiParameters(
          parseAbiParameters("bytes32,uint32,uint8,uint256,address,address"),
          payload,
        );
        if (assetID === asset) {
          assert.equal(assetDirection, direction);
          const messageID = bridgeMessageID(wire),
            outcome = hash("bytes32,bytes32", [tag("MESSAGE_OUTCOME_SLOT"), messageID]),
            entitlement = hash("bytes32,bytes32", [tag("REFUND_ENTITLEMENT_SLOT"), messageID]),
            paid = hash("bytes32,uint256", [messageID, paidSlots[direction]]);
          messages.push({ direction, messageID, amount, outcome, entitlement, paid });
          if (L1) need(dispatchers[0], paid);
          else {
            need(dispatchers[0], outcome);
            need(dispatchers[0], entitlement);
          }
        }
      }
    }
    const epochs = group.length ? Number((BigInt(group.length) - 1n) / capacity + 1n) : 1;
    for (let epoch = 0; epoch < epochs; epoch++) {
      const key = outboxRootSlot(domain, BigInt(epoch), epoch + 1 < epochs);
      if (L1) need(outboxes[0], key);
      roots.push(key);
    }
    if (L1) {
      need(outboxes[0], base);
      need(outboxes[0], empty);
    }
    trees.push({ direction, domain, capacity, group, base, empty, roots });
  }
}
if (endpoint !== "--offline") {
  const l1 = createPublicClient({ transport: http(read(file("sources.json")).el1) });
  const block = { blockHash: l1Hash, requireCanonical: true };
  const impl = await l1.request({
    method: "eth_getStorageAt",
    params: [escrow, implementationSlot, block],
  });
  slots.set("0x" + impl.slice(-40), new Set());
  const L1 = Object.fromEntries(
    await Promise.all(
      [...slots].map(async ([address, keys]) => {
        // geth caps eth_getProof at 1024 storage keys per request.
        const limit = 1024,
          ordered = [...keys];
        const page = (start) =>
          l1.request({
            method: "eth_getProof",
            params: [address, ordered.slice(start, start + limit), block],
          });
        const opening = await page(0);
        for (let start = limit; start < ordered.length; start += limit) {
          const next = await page(start);
          opening.storageProof.push(...next.storageProof);
        }
        return [address, opening];
      }),
    ),
  );
  const HubCode = await l1.request({ method: "eth_getCode", params: [start, block] });
  writeFileSync(
    openings,
    JSON.stringify({ checkpoint, L1, L2: {}, HubImplementation: start, HubCode, EscrowCreation }),
  );
}
assert.equal(
  read(openings).EscrowCreation,
  EscrowCreation,
  "missing approved fresh-domain custody constructor",
);
const verified = parseProtocolJSON(
  execFileSync(
    ...checkpointRecoveryCommand([
      "verify-accepted",
      "--checkpoint-id",
      checkpoint,
      "--registration",
      reg,
      "--preset",
      authority.preset ?? "mainnet",
      "--gloas-epoch",
      String(authority.gloasEpoch),
      "--accounts",
      openings,
      "--route",
      file("route.json"),
      "--accepted-id",
      acceptedID,
      "--accepted-evidence",
      evidence,
    ]),
  ),
);
assert.equal(verified.ExecutionHash, l2Hash);
assert.equal(verified.L1Hash, l1Hash);
const addr = (map, key) =>
  Object.entries(map).find(([k]) => k.toLowerCase() === key.toLowerCase())?.[1];
const l1Word = (account, key) => {
  const v = addr(verified.L1, account)?.Words[key];
  assert(v, "missing Ethereum storage proof " + key);
  return v;
};
assert.equal(
  BigInt(l1Word(b.Settlement.Proxy.Account, latest)),
  BigInt(verified.H),
  "Ethereum tip has accepted a newer Metis state",
);
assert.equal(verified.Escrow.toLowerCase(), escrow.toLowerCase());
// The approved transparent proxy creates its immutable ProxyAdmin as its first child.
const proxy = read(
  "contracts/out/TransparentUpgradeableProxy.sol/TransparentUpgradeableProxy.default.json",
).deployedBytecode;
const proxyCode = hexToBytes(proxy.object);
const admin = word(BigInt(getContractAddress({ from: escrow, nonce: 1n })));
const refs = Object.values(proxy.immutableReferences);
assert.equal(refs.length, 1);
for (const { start, length } of refs[0]) {
  assert.equal(length, 32);
  proxyCode.set(hexToBytes(admin), start);
}
assert.equal(addr(verified.L1, escrow).CodeHash, keccak256(proxyCode), "unexpected custody proxy");
for (const deployment of [b.Hub, b.Receiver]) {
  assert.equal(addr(verified.L1, deployment.Proxy.Account).CodeHash, deployment.Proxy.CodeHash);
  assert.equal(
    addr(verified.L1, deployment.Implementation.Account).CodeHash,
    deployment.Implementation.CodeHash,
  );
  assert.equal(
    BigInt(l1Word(deployment.Proxy.Account, implementationSlot)),
    BigInt(deployment.Implementation.Account),
  );
}
assert.equal(
  addr(verified.L1, token).CodeHash,
  keccak256(art("DevelopmentMETIS").deployedBytecode.object),
);
const accounts = new Map(snapshot.Accounts.map((a) => [a.Key, a]));
const account = (address) => {
  const a = accounts.get(keccak256(address));
  assert(a, "missing installed account " + address);
  return a;
};
const storage = new Map(
  [dispatchers[1], outboxes[1]].map((address) => [
    address,
    new Map((account(address).Slots ?? []).map((slot) => [slot.Key, slot.Value])),
  ]),
);
const l2Word = (address, key) => {
  const value = storage.get(address).get(keccak256(key));
  return value ? word(BigInt(fromRlp(bytesToHex(Buffer.from(value, "base64"))))) : zeroHash;
};
const words = [l1Word, l2Word];
for (const { direction, capacity, group, base, empty, roots } of trees) {
  const get = (key) => words[direction](outboxes[direction], key);
  const packed = BigInt(get(base));
  assert.equal(BigInt.asUintN(64, packed), capacity, "Outbox capacity mismatch");
  assert.equal(packed >> 64n, BigInt(group.length), "source history incomplete");
  for (let epoch = 0; epoch < roots.length; epoch++) {
    let row = group
      .slice(Number(BigInt(epoch) * capacity), Number(BigInt(epoch + 1) * capacity))
      .map(bridgeLeaf);
    let zero = get(empty);
    for (let level = 0; level < 32; level++) {
      if (row.length % 2) row.push(zero);
      row = Array.from({ length: row.length / 2 }, (_, i) => pair(row[i * 2], row[i * 2 + 1]));
      zero = pair(zero, zero);
    }
    assert.equal(
      row[0] ?? zero,
      get(roots[epoch]),
      "envelopes differ from authenticated epoch root",
    );
  }
}
const principal = [0n, 0n],
  classified = [];
for (const { direction, messageID, amount, outcome, entitlement, paid } of messages) {
  const dst = 1 - direction,
    result = BigInt(words[dst](dispatchers[dst], outcome)),
    refund = words[dst](dispatchers[dst], entitlement) !== zeroHash,
    payment = BigInt(words[direction](dispatchers[direction], paid));
  assert(
    [0n, 1n, 3n].includes(result) &&
      refund === (result === 3n) &&
      [0n, 1n].includes(payment) &&
      (!payment || refund),
    "inconsistent terminal/refund state",
  );
  if (!payment && result !== 1n) principal[direction] += amount;
  classified.push({
    direction,
    messageID,
    amount: String(amount),
    status: payment ? "paid" : refund ? "unpaid-refund" : result === 1n ? "delivered" : "in-flight",
  });
}
const reserve = BigInt(account(system.L2NativeReserve).Account.Balance);
const evm = snapshot.Accounts.reduce((sum, row) => sum + BigInt(row.Account.Balance), 0n);
const custody = snapshot.Config.Custody;
let cl = [
  custody.BondGwei,
  custody.UnpaidPrincipalGwei,
  custody.PendingPenaltyGwei,
  custody.RewardPoolGwei,
].reduce((x, y) => x + BigInt(y), 0n);
for (const leaf of snapshot.Ledger ?? [])
  if ([1, 2].includes(leaf.Namespace)) {
    const raw = Buffer.from(leaf.Data, "base64");
    assert.equal(raw.length, 64);
    // SSZ Reward.Total already includes its reserved, unpaid portion.
    cl += BigInt(bytesToHex(raw.subarray(0, 32).reverse()));
  }
const U = evm - reserve + parseGwei(String(cl)),
  B = BigInt(l1Word(token, backingSlot));
const margin = B - U - principal[0] - principal[1];
const report = {
  acceptedID,
  checkpoint,
  l1Hash,
  l2Hash,
  height: verified.H,
  backingWei: String(B),
  evmWei: String(evm),
  custodyGwei: String(cl),
  reserveWei: String(reserve),
  outsideWei: String(U),
  pendingEMWei: String(principal[0]),
  pendingMEWei: String(principal[1]),
  marginWei: String(margin),
  messages: classified,
};
assert(margin >= 0n, "METIS principal liabilities exceed fresh-domain escrow");
if (endpoint !== "--offline") writeFileSync(file(name + ".solvency.json"), JSON.stringify(report));
console.log(JSON.stringify(report));
