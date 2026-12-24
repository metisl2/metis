// Reconstruct all outstanding principal at a single finalized Ethereum / Accepted cut.
import { legacyApprovals } from "../deployment/legacy.mjs";
import { routeSlot } from "./openings.mjs";
import { verifiedCheckpoint, nativeAccepted } from "../da/native.mjs";
import { historyRules, checkpointRuleFlags } from "../genesis/checkpoint.mjs";
import { checkpointRecoveryCommand } from "../go-command.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  bytesToHex,
  createPublicClient,
  encodeAbiParameters,
  decodeAbiParameters,
  fromRlp,
  http,
  keccak256,
  parseAbiParameters,
  parseGwei,
  toHex,
  zeroHash,
  zeroAddress,
} from "viem";
import {
  messageStatusSlot,
  bridgeMessageID,
  bridgeSourceDomain,
  bridgeTreeSlot,
  assetType,
  assetKind,
  envelopeType,
} from "@metisl2/sdk/bridge";
import { outboxRootSlot } from "@metisl2/sdk/outbox-opening";
import { parseProtocolJSON } from "../da/protocol-json.mjs";
import { archiveLogs, events, appliedOrigin, historyBufferBytes } from "./accounting-history.mjs";
import {
  aggregate,
  classify,
  epochRoot,
  checkLegacyInventory,
  checkLegacyActivation,
  legacyPaths,
} from "./solvency.mjs";

const lower = (a) => a.toLowerCase();
const encode = (value) => JSON.stringify(value, (_, v) => (typeof v === "bigint" ? String(v) : v));

async function run() {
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
    system = read("spec/protocol/v1.json").SystemAddresses;
  const route = read(file("route.json"));
  assert.equal(route.address.toLowerCase(), b.Settlement.Account.toLowerCase());
  assert.equal(route.proxyCodeHash, b.Settlement.CodeHash);
  assert.equal(route.instance, b.SettlementInstance);
  assert.equal(route.network, manifest.Instance);
  const art = (n) => read("contracts/out/" + n + ".sol/" + n + ".json");
  const layout = (n, field) =>
    BigInt(art(n).storageLayout.storage.find((x) => x.label === field).slot);
  const word = (n) => toHex(n, { size: 32 });
  const hash = (types, args) => keccak256(encodeAbiParameters(parseAbiParameters(types), args));
  const { acceptedID } = read(file(name + ".accepted.json"));
  // The report names the cut. The account openings contain only L1 and L2 proofs.
  // Offline verification must still pin the cut to an independently approved ID.
  const checkpoint =
    endpoint === "--offline"
      ? read(file(name + ".solvency.json")).checkpoint
      : verifiedCheckpoint(work, acceptedID);
  if (endpoint === "--offline") {
    assert.equal(
      checkpoint,
      registeredID,
      "independently registered checkpoint required for offline cut",
    );
    nativeAccepted(work, acceptedID, checkpoint);
  }
  const reg = file("accepted-finality", checkpoint + ".registration.json");
  const evidence = file("accepted-finality", acceptedID + "." + checkpoint + ".evidence.json");
  const l1RLP = read(evidence).History.ExecutionRLP,
    l1Hash = keccak256(l1RLP),
    l1Height = BigInt(fromRlp(l1RLP)[8]);
  const scratch = mkdtempSync(join(tmpdir(), "metis-solvency-"));
  let snapshot, inventory;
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
        "--history-version",
        String(read(reg).HistoryVersion),
        "--accepted-id",
        acceptedID,
        "--registration",
        reg,
        "--accepted-evidence",
        evidence,
        "--legacy-inventory",
        join(scratch, "legacy.json"),
        out,
      ],
      { stdio: ["ignore", "ignore", "inherit"] },
    );
    snapshot = read(out);
    inventory = read(join(scratch, "legacy.json"));
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
  const head = snapshot.Headers[0],
    l2Hash = head.hash;

  assert.equal(inventory.ExecutionHash, l2Hash, "inventory belongs to another cut");
  const offline = endpoint === "--offline";
  const genesis = read(file("source/evidence.json")).header;
  const published = snapshot.Sources?.length
    ? snapshot.Sources.at(-1).History.Evidence.header
    : genesis;
  const accounts = new Map(snapshot.Accounts.map((a) => [a.Key, a]));
  const account = (address) => {
    const a = accounts.get(keccak256(address));
    assert(a, "missing installed account " + address);
    return a;
  };
  const codeHash = (address) => keccak256(bytesToHex(Buffer.from(account(address).Code, "base64")));
  const storage = new Map();
  const l2Word = (address, key) => {
    if (!storage.has(address))
      storage.set(address, new Map((account(address).Slots ?? []).map((s) => [s.Key, s.Value])));
    const raw = storage.get(address).get(keccak256(key));
    return raw ? word(BigInt(fromRlp(bytesToHex(Buffer.from(raw, "base64"))))) : zeroHash;
  };
  const applied = appliedOrigin((k) => l2Word(system.L1Origin, k), authority.genesis);
  const outboxes = [b.Hub.Account, system.L2Outbox];
  const dispatchers = [b.Receiver.Account, system.L2BridgeDispatcher];
  const registries = [b.Registry.Account, system.L2AssetMappingRegistry];
  const slots = new Map();
  const need = (addr, key) => {
    addr = lower(addr);
    if (!slots.has(addr)) slots.set(addr, new Set());
    if (key) slots.get(addr).add(key);
  };
  for (const { Account } of [b.Hub, b.Receiver, b.Escrow, b.Registry]) need(Account);
  const latest = word(layout("L1Settlement", "latestAcceptedHeight"));
  need(b.Settlement.Account, latest);
  const nativeToken = lower(b.L1METISToken),
    escrow = b.Escrow.Account;
  assert.equal(lower(cfg.l1Escrow), lower(escrow));
  const l2Start = BigInt(manifest.ExecutionGenesisHeight ?? 0);
  const l1Start =
    BigInt(genesis.number) < BigInt(cfg.l1HubFromBlock)
      ? BigInt(genesis.number)
      : BigInt(cfg.l1HubFromBlock);
  const logs = [0, 1].map((i) =>
    archiveLogs({
      endpoint: offline ? "--offline" : i === 0 ? read(file("sources.json")).el1 : endpoint,
      archive: file(name + ".solvency-" + (i === 0 ? "ethereum" : "metis") + ".json.gz"),
      head: i === 0 ? l1Hash : l2Hash,
      height: i === 0 ? l1Height : head.number,
      from: i === 0 ? l1Start : l2Start,
      contracts: [outboxes[i], registries[i], dispatchers[i]],
      anchors:
        i === 0
          ? [genesis, published, applied]
          : [{ number: l2Start, hash: read(file("source/commitments.json")).ExecutionBlockHash }],
    }),
  );
  const registrations = logs.map((ls, i) => {
    const routes = new Map();
    for (const entry of events(
      ls,
      registries[i],
      art("AssetMappingRegistry").abi,
      "AssetRegistered",
    )) {
      assert(!routes.has(entry.commitment), "duplicate C");
      routes.set(entry.commitment, entry);
    }
    return routes;
  });
  const routeKey = (c) => hash("bytes32,uint256", [c, 1n]);
  const bindingKey = (asset) => hash("address,uint256", [asset, 0n]);
  const reservations = (inventory.Tokens ?? []).map(({ L1Token, L2Asset }) => {
    const pair = hash("address,uint256", [
      L2Asset,
      layout("LegacyAssetMappingRegistry", "legacyUnderlying"),
    ]);
    const reserved = hash("address,uint256", [
      L1Token,
      layout("LegacyAssetMappingRegistry", "hasLegacyToken"),
    ]);
    need(registries[0], pair);
    need(registries[0], reserved);
    return { pair, reserved, L1Token };
  });
  for (const [c, { registration: r }] of registrations[0]) {
    need(registries[0], routeKey(c));
    need(registries[0], bindingKey(r.l2Asset));
  }
  const reserve = BigInt(account(system.L2NativeReserve).Account.Balance);
  const evm = snapshot.Accounts.reduce((sum, row) => sum + BigInt(row.Account.Balance), 0n);
  const custody = snapshot.Config.Custody;
  let cl = [
    custody.BondGwei,
    custody.BidBalanceGwei,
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

  const outside = evm - reserve + parseGwei(String(cl));
  const representations = [
    { token: nativeToken, asset: lower(system.L2NativeReserve), supply: outside },
    {
      token: zeroAddress,
      asset: lower(system.L2ETH),
      supply: BigInt(l2Word(system.L2ETH, word(layout("L2ETH", "_totalSupply")))),
    },
    ...(inventory.Tokens ?? []).map((t) => ({
      token: lower(t.L1Token),
      asset: lower(t.L2Asset),
      supply: BigInt(t.Supply),
    })),
  ];
  const supplySlot = word(layout("BridgedERC20", "_totalSupply"));
  for (const [c, { kind, registration: r }] of registrations[1]) {
    const token = lower(r.l1Token),
      asset = lower(r.l2Asset);
    assert.equal(codeHash(asset), r.l2CodeHash, "representation runtime differs");
    if (kind === 3)
      representations.push({ token, asset, supply: BigInt(l2Word(asset, supplySlot)) });
    else {
      assert(
        [1, 2, 4].includes(kind) &&
          representations.some((t) => t.token === token && t.asset === asset),
        "missing inherited or native representation",
      );
      if (kind === 4)
        assert.equal(
          l2Word(registries[1], hash("bytes32,uint256", [c, 3n])),
          r.l2CodeHash,
          "historical runtime commitment differs",
        );
    }
  }
  const tokens = new Set(representations.map((r) => r.token));
  const layouts = process.env.METIS_ASSET_LAYOUTS ? read(process.env.METIS_ASSET_LAYOUTS) : null;
  if (layouts)
    assert.equal(layouts.L1Hash, l1Hash, "backing approval belongs to another Ethereum cut");
  const backingInputs = [...tokens].map((token) => {
    const isETH = token === zeroAddress,
      isMETIS = token === nativeToken;
    let code,
      slot,
      excluded = 0n;
    if (layouts) {
      const entry = layouts.Tokens[token];
      assert(entry, "missing approved attribution for " + token);
      excluded = BigInt(entry.Excluded);
      if (!isETH) {
        code = entry.CodeHash;
        slot = entry.EscrowBalanceSlot;
        assert(slot && code, "missing token storage approval");
      }
    } else if (!isETH) {
      const name = isMETIS ? "DevelopmentMETIS" : "DevelopmentERC20";
      assert(isMETIS || token === lower(cfg.l1Token), "unapproved ERC20 layout for " + token);
      code = keccak256(art(name).deployedBytecode.object);
      slot = hash("address,uint256", [escrow, layout(name, "_balances")]);
    }
    const lockedSlot =
      isMETIS || isETH
        ? undefined
        : hash("address,uint256", [token, layout("L1BridgeEscrow", "lockedERC20")]);
    if (slot) need(token, slot);
    if (lockedSlot) need(escrow, lockedSlot);
    return { token, code, slot, excluded, lockedSlot };
  });

  const trees = [],
    debits = [];
  const receipts = logs.map((ls, i) => {
    const abi = art(i === 0 ? "L1BridgeDispatcher" : "L2BridgeDispatcher").abi;
    const map = new Map();
    for (const name of ["MessageExecuted", "AssetCancelled", "PrincipalRefunded"]) {
      for (const row of events(ls, dispatchers[i], abi, name)) {
        assert(!map.has(row.messageId), "conflicting terminal receipts");
        map.set(row.messageId, { name, ...row });
      }
    }
    return map;
  });
  const capacity = BigInt(b.EpochCapacity);
  for (const direction of [0, 1]) {
    const L1 = direction === 0;
    const domain = bridgeSourceDomain({
      sourceChainId: BigInt(L1 ? b.L1ChainID : manifest.ChainID),
      sourceNetworkInstanceId: L1 ? authority.genesis : manifest.Instance,
      targetChainId: BigInt(L1 ? manifest.ChainID : b.L1ChainID),
      targetNetworkInstanceId: L1 ? manifest.Instance : authority.genesis,
      outboxInstanceId: L1 ? b.L1OutboxInstanceID : b.L2OutboxInstanceID,
      bridgeVersion: L1 ? b.L1BridgeVersion : b.L2BridgeVersion,
      direction,
    });
    const leaves = [];
    if (L1) {
      for (const [c, { kind }] of registrations[0])
        if (kind === 4) need(outboxes[0], routeSlot(domain, c));
    }
    for (const log of events(
      logs[direction],
      outboxes[direction],
      art(L1 ? "L1BridgeHub" : "L2Outbox").abi,
      "MessageAppended",
    )) {
      const { nonce, sourceSender, messageType, payload } = log;
      assert.equal(nonce, BigInt(leaves.length), "source history incomplete");
      const wire = encodeAbiParameters(envelopeType, [sourceSender, messageType, payload]);
      const messageID = bridgeMessageID(domain, nonce, wire);
      assert.equal(messageID, log.messageId, "noncanonical source event");
      leaves.push(messageID);
      if (messageType !== assetKind) continue;
      const [c, amount, , refundRecipient] = decodeAbiParameters(assetType, payload);
      const row = registrations[1].get(c);
      assert(row && registrations[0].has(c), "unregistered source or target C");
      assert(row.registration.directions & (1 << direction), "wrong mapping direction");
      const debit = hash("bytes32,uint256", [messageID, 3n]),
        outcome = messageStatusSlot(messageID),
        sourceRoute = routeSlot(domain, c);
      if (L1) {
        need(outboxes[0], debit);
        need(outboxes[0], sourceRoute);
      } else need(dispatchers[0], outcome);
      debits.push({
        messageID,
        nonce,
        domain,
        amount,
        token: lower(row.registration.l1Token),
        commitment: c,
        refundRecipient,
        direction,
        debit,
        outcome,
        sourceRoute,
        sourceBlockHash: log.blockHash,
        receipt: log.receipt,
        logIndex: log.index,
      });
    }
    const base = bridgeTreeSlot(domain),
      roots = [];
    if (L1) need(outboxes[0], base);
    for (let off = 0; off < Math.max(1, leaves.length); off += Number(capacity)) {
      const key = outboxRootSlot(domain, BigInt(roots.length));
      if (L1) need(outboxes[0], key);
      roots.push({ key, root: epochRoot(leaves.slice(off, off + Number(capacity))) });
    }
    trees.push({ domain, count: BigInt(leaves.length), base, roots });
  }
  const openings = file(name + ".solvency-openings.json");
  if (endpoint !== "--offline") {
    const l1 = createPublicClient({ transport: http(read(file("sources.json")).el1) });
    const block = { blockHash: l1Hash, requireCanonical: true };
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
    writeFileSync(openings, JSON.stringify({ L1, L2: {} }));
  }
  const verified = parseProtocolJSON(
    execFileSync(
      ...checkpointRecoveryCommand([
        "verify-accepted",
        "--checkpoint-id",
        checkpoint,
        "--registration",
        reg,
        ...checkpointRuleFlags(
          historyRules(authority, authority.genesis, read(reg).HistoryVersion),
        ),
        "--accounts",
        openings,
        "--route",
        file("route.json"),
        "--accepted-id",
        acceptedID,
        "--accepted-evidence",
        evidence,
      ]),
      { maxBuffer: historyBufferBytes },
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
    BigInt(l1Word(b.Settlement.Account, latest)),
    BigInt(verified.H),
    "Ethereum tip has accepted a newer Metis state",
  );

  for (const d of [b.Hub, b.Receiver, b.Escrow, b.Registry, b.Settlement]) {
    assert.equal(addr(verified.L1, d.Account).CodeHash, d.CodeHash);
  }
  assert.equal(BigInt(verified.E), BigInt(head.number), "different execution height");
  const words = [l1Word, l2Word];
  for (const i of [0, 1]) {
    for (const { pair, reserved, L1Token } of reservations) {
      assert.equal(
        BigInt(words[i](registries[i], pair)),
        BigInt(L1Token),
        "original token reservation differs",
      );
      assert.equal(BigInt(words[i](registries[i], reserved)), 1n, "underlying not reserved");
    }
    const { base, count, roots, domain } = trees[i];
    const packed = BigInt(words[i](outboxes[i], base));
    assert.equal(packed, capacity | (count << 64n), "source history incomplete");
    for (const { key, root } of roots)
      assert.equal(
        words[i](outboxes[i], key),
        root,
        "source receipts differ from authenticated epoch root",
      );
    if (i === 1) {
      const checkpoint = verified.Outbox;
      if (checkpoint.present) {
        assert.equal(checkpoint.identity, domain);
        assert.equal(BigInt(checkpoint.count), count);
        assert.equal(checkpoint.root, roots.at(-1).root);
      } else assert.equal(count, 0n, "absent checkpoint after sending");
    }
    for (const [c, { kind, registration: r }] of registrations[i]) {
      const binding = BigInt(r.l1Token) | (BigInt(kind) << 160n) | (BigInt(r.decimals) << 168n);
      const route =
        BigInt(r.l2Asset) | (BigInt(r.generation) << 160n) | (BigInt(r.directions) << 192n);
      assert.equal(BigInt(words[i](registries[i], routeKey(c))), route, "registry route differs");
      assert.equal(
        BigInt(words[i](registries[i], bindingKey(r.l2Asset))),
        binding,
        "registry binding differs",
      );
      if (i === 0 && registrations[1].has(c)) {
        const remote = registrations[1].get(c);
        assert.equal(kind, remote.kind);
        assert.deepEqual(r, remote.registration, "different registered mapping");
      }
      if (BigInt(r.l1Token))
        assert.equal(addr(verified.L1, r.l1Token)?.CodeHash, r.l1CodeHash, "unverified underlying");
    }
  }
  const backing = backingInputs.map(({ token, slot, code, lockedSlot, excluded }) => {
    if (code)
      assert.equal(
        addr(verified.L1, token)?.CodeHash,
        code,
        "unapproved Ethereum token storage layout",
      );
    const actual = slot
      ? BigInt(l1Word(token, slot))
      : BigInt(addr(verified.L1, escrow).BalanceWei);
    const locked = lockedSlot ? BigInt(l1Word(escrow, lockedSlot)) : undefined;
    return { token, actual, excluded, locked };
  });
  const messages = debits.map((m) => {
    const { direction, nonce, messageID } = m,
      dst = 1 - direction;
    const result = BigInt(words[dst](dispatchers[dst], m.outcome));
    const debit = BigInt(words[direction](outboxes[direction], m.debit));
    const route = BigInt(words[direction](outboxes[direction], m.sourceRoute));
    const status = classify({ nonce, count: trees[direction].count, debit, result, route });
    const delivery = receipts[dst].get(messageID),
      refund = receipts[direction].get(messageID);
    if (status === "delivered") assert.equal(delivery?.name, "MessageExecuted");
    else if (status === "unpaid-refund" || status === "paid") {
      assert.equal(delivery?.name, "AssetCancelled");
      assert.equal(
        BigInt(delivery.reason) | (BigInt(delivery.cutoff) << 8n),
        result,
        "cancellation receipt differs",
      );
    } else assert(!delivery, "unexpected terminal receipt");
    if (status === "paid") {
      assert.equal(refund?.name, "PrincipalRefunded");
      assert.equal(refund.amount, m.amount);
      assert.equal(lower(refund.refundRecipient), lower(m.refundRecipient));
    } else assert(!refund, "unexpected refund receipt");
    return {
      ...m,
      debitWord: debit,
      resultWord: result,
      sourceRouteWord: route,
      status,
      delivery,
      refund,
    };
  });
  const assets = aggregate({ representations, backing, messages });
  const metis = assets.find((a) => a.token === nativeToken);
  assert.equal(
    Boolean(manifest.Migration),
    Boolean(inventory.ControllerCodeHash),
    "different migration mode",
  );
  const approved = manifest.Migration
    ? legacyApprovals(manifest, authority.genesis, inventory.ControllerCodeHash).rows
    : [];
  assert.equal(
    inventory.ApprovedMappings ?? zeroHash,
    manifest.Migration?.ApprovedMappings ?? zeroHash,
    "installed approval root differs",
  );
  const legacy = checkLegacyInventory(
    manifest.Migration,
    inventory,
    registrations,
    assets,
    messages,
    approved.map(({ leaf }) => leaf),
  );
  if (legacy.approvals.length || legacy.inherited.length) {
    for (const i of [0, 1]) {
      const outbox = art(i === 0 ? "L1BridgeHub" : "L2Outbox");
      const dispatcher = art(i === 0 ? "L1BridgeDispatcher" : "L2BridgeDispatcher");
      const sending = events(logs[i], outboxes[i], outbox.abi, "SendRouteChanged");
      const changes = [
        ...sending,
        ...events(logs[i], dispatchers[i], dispatcher.abi, "ReceiveRouteChanged"),
      ];
      checkLegacyActivation(legacy.approvals, registrations[i], changes, logs[i]);
      const paths = legacyPaths(registrations[i], sending, (c) =>
        BigInt(words[i](outboxes[i], routeSlot(trees[i].domain, c))),
      );
      for (const row of legacy.inherited)
        row[i === 0 ? "deposits" : "withdrawals"] = paths.get(row.asset) ?? [];
    }
  }
  const mappings = [...new Set(registrations.flatMap((m) => [...m.keys()]))].map((c) => ({
    commitment: c,
    ethereum: registrations[0].get(c) ?? null,
    metis: registrations[1].get(c) ?? null,
  }));
  const report = {
    acceptedID,
    checkpoint,
    l1Hash,
    l2Hash,
    height: verified.H,
    ethereumHeight: l1Height,
    executionHeight: verified.E,
    published: { number: String(BigInt(published.number)), hash: published.hash },
    applied,
    backingWei: metis.B,
    evmWei: evm,
    custodyGwei: cl,
    reserveWei: reserve,
    outsideWei: outside,
    pendingEMWei: metis.P_EM,
    pendingMEWei: metis.P_ME,
    marginWei: metis.margin,
    mappings,
    legacy,
    trees,
    messages,
    assets,
    status: assets.every((a) => a.solvent) ? "solvent" : "deficit",
  };
  if (!offline) writeFileSync(file(name + ".solvency.json"), encode(report));
  console.log(encode(report));
  if (report.status === "deficit") process.exitCode = 1;
}
run().catch((error) => {
  console.error(encode({ status: "unconfirmed", reason: error.message }));
  process.exitCode = 1;
});
