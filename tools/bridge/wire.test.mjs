import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import test from "node:test";
import {
  decodeAbiParameters,
  decodeFunctionData,
  encodeAbiParameters,
  encodeFunctionData,
  size,
  parseAbiParameters,
  keccak256,
  stringToHex,
  toHex,
  toFunctionSelector,
  concatHex,
} from "viem";

const read = (path) => JSON.parse(readFileSync(new URL("../../" + path, import.meta.url)));
const vector = (name) => read("spec/testvectors/bridge/" + name + ".json");
const enc = (types, ...fields) => encodeAbiParameters(parseAbiParameters(types), fields);
const tag = (s) => keccak256(stringToHex("METIS_" + s + "_V1"));
const word = (n) => toHex(BigInt(n), { size: 32 });
const addr = (v) => toHex(BigInt(v), { size: 20 });
const H = (types, ...fields) => keccak256(enc(types, ...fields));
test("bridge references match checked-in data", () => {
  for (const kind of ["wire", "asset", "generic", "ranges"]) {
    const out = execFileSync(process.execPath, ["spec/testvectors/scripts/bridge.mjs", kind], {
      cwd: new URL("../../", import.meta.url),
    });
    assert.deepEqual(JSON.parse(out), vector(kind));
  }
});
test("standard ABI reproduces domain, registration, identity, event and execution bytes", () => {
  const w = vector("wire");
  const D = H(
    "bytes32,bytes32,bytes32,address,address,address,address,address,address,address,address,address",
    tag("ASSET_DOMAIN"),
    ...w.environment.slice(0, 2),
    ...w.environment.slice(2).map(addr),
  );
  assert.equal(D, w.assetDomain);
  const r = w.registration;
  const reg = [addr(r[0]), addr(r[1]), ...r.slice(2, 5).map(Number), ...r.slice(5)];
  const fields = "bytes32,bytes32,uint8,(address,address,uint32,uint8,uint8,bytes32,bytes32)";
  assert.equal(enc(fields, tag("ASSET_MAPPING"), D, 3, reg), w.ordinary);
  assert.equal(keccak256(w.ordinary), w.commitment);
  assert.equal(
    enc(
      fields + ",address,bytes32,(bytes32,bytes32,bytes32,uint256,uint256)",
      tag("LEGACY_MAPPING_APPROVAL"),
      D,
      4,
      reg,
      w.controller,
      w.controllerCodeHash,
      [...w.funding.slice(0, 3), ...w.funding.slice(3).map(BigInt)],
    ),
    w.inherited,
  );
  assert.equal(keccak256(w.inherited), w.approval);
  for (const v of [...vector("asset"), ...vector("generic"), w.maxNonce]) {
    const d = v.descriptor,
      m = v.message;
    const S = H(
      "bytes32,uint256,bytes32,uint256,bytes32,bytes32,uint32,uint8",
      tag("SOURCE_DOMAIN"),
      BigInt(d.sourceChainId),
      d.sourceNetworkInstanceId,
      BigInt(d.targetChainId),
      d.targetNetworkInstanceId,
      d.outboxInstanceId,
      d.bridgeVersion,
      d.direction,
    );
    assert.equal(v.sourceDomain, S);
    const payload =
      v.messageType === 1
        ? enc(
            "bytes32,uint256,address,address",
            w.commitment,
            BigInt(m.amount),
            m.recipient,
            m.refundRecipient,
          )
        : enc("address,bytes,uint64", m.target, m.data, BigInt(m.targetGas));
    assert.equal(payload, v.payload);
    assert.equal(v.canonical, enc("address,uint8,bytes", m.sourceSender, v.messageType, payload));
    assert.equal(
      v.messageID,
      H(
        "bytes32,bytes32,uint64,address,uint8,bytes",
        tag("MESSAGE_ID"),
        S,
        BigInt(m.sourceNonce),
        m.sourceSender,
        v.messageType,
        payload,
      ),
    );
    assert.equal(v.sourceKey, H("bytes32,bytes32,address", tag("SOURCE_KEY"), S, m.sourceSender));
    assert.equal(v.event.data, enc("uint8,bytes,uint64,uint256", v.messageType, payload, 9n, 10n));
    assert.deepEqual(v.event.topics.slice(1), [
      v.messageID,
      word(m.sourceNonce),
      word(m.sourceSender),
    ]);
  }
  const s = w.slots;
  assert.equal(s.tree, H("bytes32,uint256", s.domain, 0n));
  assert.equal(s.root, H("uint64,uint256", 1n, BigInt(s.tree) + 1n));
  assert.equal(s.route, H("bytes32,bytes32", s.commitment, H("bytes32,uint256", s.domain, 1n)));
  assert.equal(s.result, H("bytes32,uint256", s.id, 0n));
  assert.equal(s.debit, H("bytes32,uint256", s.id, 3n));
  assert.equal(w.words.cancelledByRetirement, word((42n << 8n) + 3n));
  const root = keccak256(
    concatHex([
      s.id,
      H(
        "bytes32,bytes32,uint64,address,uint8,bytes",
        tag("MESSAGE_ID"),
        s.domain,
        8n,
        addr(8),
        2,
        enc("address,bytes,uint64", addr(11), "0x", 65537n),
      ),
    ]),
  );
  assert.equal(w.request, concatHex(["0x71", enc("bytes32,bytes32,uint64", s.domain, root, 9n)]));
  assert.equal(
    toFunctionSelector("executionCheckpoint()"),
    read("spec/protocol/bridge.json").checkpoint.selector,
  );
  for (const a of w.principal) {
    const args = [toFunctionSelector(a.sig), a.id, w.commitment];
    const amount = (1n << 96n) + 1n;
    const bytes =
      a.purpose === "debit"
        ? enc("bytes4,bytes32,bytes32,address,address,uint256", ...args, a.token, addr(8), amount)
        : enc(
            "bytes4,bytes32,bytes32,uint8,address,address,uint256",
            ...args,
            Number(a.purpose === "refund"),
            a.token,
            addr(a.purpose === "refund" ? 12 : 11),
            amount,
          );
    assert.equal(a.preimage, bytes);
    assert.equal(a.pending, H("address,bytes32", a.fund, keccak256(bytes)));
  }
});

test("Ethereum account and compressed storage openings are reproducible", () => {
  const output = execFileSync(process.execPath, ["sdk/bridge-proof-vectors.mjs"], {
    cwd: new URL("../../", import.meta.url),
  });
  assert.deepEqual(JSON.parse(output), vector("openings"));
});

const compiled = (contract, unit = contract) =>
  read("contracts/out/" + unit + ".sol/" + contract + ".json");
const shape = (item) => [item.type, item.components?.map(shape), item.indexed];
const signature = (item) => [
  item.type,
  item.name,
  item.inputs.map(shape),
  item.outputs?.map(shape),
  item.stateMutability,
  item.anonymous,
];
test("deployed business interfaces preserve wire types, indexed fields and payability", () => {
  const implementations = [
    ["IL1Outbox", "L1BridgeHub"],
    ["IL2Outbox", "L2Outbox"],
    ["IL1Dispatcher", "L1BridgeDispatcher"],
    ["IL2Dispatcher", "L2BridgeDispatcher"],
    ["IRegistry", "L1AssetMappingRegistry", "AssetMappingRegistry"],
    ["IRegistry", "L2AssetMappingRegistry", "AssetMappingRegistry"],
    ...["LegacyL1AssetMappingRegistry", "LegacyL2AssetMappingRegistry"].flatMap((name) =>
      ["IRegistry", "ILegacyAdmission"].map((iface) => [iface, name, "LegacyAssetMappingRegistry"]),
    ),
    ["ILegacyRegistryInitializer", "LegacyL1AssetMappingRegistry", "LegacyAssetMappingRegistry"],
    ["IEscrow", "L1BridgeEscrow"],
    ["IEscrow", "LegacyL1BridgeEscrow", "L1BridgeEscrow"],
    ["ILegacyBacking", "LegacyL1BridgeEscrow", "L1BridgeEscrow"],
    ["IReserve", "L2NativeReserve"],
    ...["BridgeAssetToken", "L2BridgeETH", "LegacyTokenController"].map((name) => [
      "IRepresentation",
      name,
    ]),
    ["IGenericCaller", "GenericCaller"],
    ["IGenericCallerFactory", "GenericCallerFactory"],
  ];
  for (const [iface, impl, unit] of implementations) {
    const actual = compiled(impl, unit).abi;
    for (const entry of compiled(iface, "Bridge").abi) {
      const member = actual.find((x) => x.type === entry.type && x.name === entry.name);
      const key = impl + "." + entry.name;
      assert.ok(member, key);
      assert.deepEqual(signature(member), signature(entry), key);
    }
  }
});
test("compiler layouts preserve raw proof keys, counters and packed status words", () => {
  const spec = read("spec/protocol/bridge.json");
  const slots = (fields) => fields.map((f) => [f.label, Number(f.slot), f.offset]);
  const check = (fields, expected) => assert.deepEqual(slots(fields), expected);
  const policy = spec.legacyERC20;
  assert.equal(policy.directions, 3);
  assert.equal(policy.allowStandardForInheritedUnderlying, false);
  assert.deepEqual(policy.requireEnabledSameTokenSuccessor, spec.direction);
  for (const side of ["L1", "L2"]) {
    const registry = compiled(
      "Legacy" + side + "AssetMappingRegistry",
      "LegacyAssetMappingRegistry",
    );
    check(
      registry.storageLayout.storage,
      policy.registrySlots.map((name, i) => [name, i, 0]),
    );
    const ctor = registry.abi.find((f) =>
      side === "L1" ? f.name === "initialize" : f.type === "constructor",
    );
    assert.deepEqual(
      ctor.inputs.at(-1).components.map((p) => p.name.toLowerCase()),
      policy.preservedPair.map((key) => key.toLowerCase()),
    );
    const outbox = compiled(side === "L1" ? "L1BridgeHub" : "L2Outbox");
    const close = outbox.abi.find((f) => f.name === "closeAssetSending");
    assert.equal(toFunctionSelector(close), toFunctionSelector(policy.closeAssetSending));
  }
  const packed = (type, name, first) => {
    const fields = Object.values(type).find((x) => x.label === "struct " + name).members;
    check(fields, [
      [first, 0, 0],
      ["cutoff", 0, 1],
    ]);
    assert.equal(type[fields[0].type].numberOfBytes, "1");
    assert.equal(type[fields[1].type].label, "uint64");
  };
  for (const [impl, unit] of [
    ["L1BridgeHub"],
    ["L2Outbox"],
    ["L1BridgeDispatcher"],
    ["L2BridgeDispatcher"],
  ]) {
    const { storage, types } = compiled(impl, unit).storageLayout;
    const dispatcher = impl.endsWith("Dispatcher");
    const keys = dispatcher ? spec.dispatcherSlots : spec.outboxSlots;
    check(
      storage.slice(0, 4),
      keys.map((name, i) => [name, i, 0]),
    );
    if (dispatcher) {
      packed(types, "ReceiveRoute", "status");
      packed(types, "MessageResult", "code");
    } else {
      packed(types, "SendRoute", "status");
      const tree = Object.values(types).find((x) => x.label === "struct EpochIMT.Tree");
      check(tree.members, [
        ["capacity", 0, 0],
        ["globalCount", 0, 8],
        ["roots", 1, 0],
        ["frontier", 2, 0],
      ]);
    }
  }
  check(compiled("L1Origin").storageLayout.storage, [
    ["latestSequence", 0, 0],
    ["ethereumNetworkIdentity", 1, 0],
    ["records", 2, 0],
    ["slotPlusOne", 66, 0],
  ]);
});

test("wire sizes include the selector and share only the first storage proof node", () => {
  const { registration: r } = vector("wire");
  const entry = [addr(r[0]), addr(r[1]), ...r.slice(2, 5).map(Number), ...r.slice(5)];
  const register = (entries) =>
    size(
      encodeFunctionData({
        abi: compiled("IRegistry", "Bridge").abi,
        functionName: "register",
        args: [entries],
      }),
    );
  assert.equal(register([entry]), 292);
  assert.equal(register([entry, entry]), 516);
  assert.equal(
    size(
      encodeFunctionData({
        abi: compiled("IOutbox", "Bridge").abi,
        functionName: "quoteGeneric",
        args: [160000n, 4096n],
      }),
    ),
    68,
  );
  assert.equal(size(vector("asset")[0].canonical), 256);
  assert.equal(size(vector("generic")[0].canonical), 288);
  const { hub, settlement, originID, applied, bootstrap, historical, exact } = vector("openings");
  for (const item of [hub, settlement]) {
    const [first, ...tails] = item.compressed;
    assert.deepEqual([first, ...tails.map((tail) => [first[0], ...tail])], item.paths);
  }
  const shape = read("spec/protocol/bridge.json").proof;
  const original = enc(shape.applied, originID, hub.account, ...hub.paths.slice(0, 2));
  const expanded = enc("bytes[],bytes[][]", settlement.account, settlement.paths);
  assert.equal(size(applied), 1088);
  assert.equal(size(original) - size(applied), size(enc("bytes", hub.paths[0][0])));
  assert.equal(settlement.paths.length, 14);
  assert.equal(size(bootstrap), 4896);
  assert.equal(size(expanded) - size(bootstrap), 13 * size(enc("bytes", settlement.paths[0][0])));
  assert.equal(size(exact), 64);
  assert.equal(size(historical), 1120);
});

test("only a withdrawal for the deposited representation preserves redemption after delivery", () => {
  // A1 and A2 redeem representation A. B shares the same underlying but
  // redeems a different token. Explore any interleaving with one deposit of A.
  const explore = (mayPrepare) => {
    const queue = [];
    const seen = new Set();
    const visit = (routes, stage) => {
      const key = [...routes, stage].join("/");
      if (seen.has(key)) return;
      seen.add(key);
      queue.push({ routes, stage });
    };
    visit(["never", "never", "never"], 0);
    let stranded = 0;
    for (const { routes, stage } of queue) {
      if (stage === 3 && !routes.slice(0, 2).some((r) => r === "enabled" || r === "paused"))
        stranded++;
      if (stage < 3 && (stage !== 0 || mayPrepare(routes))) visit(routes, stage + 1);
      for (const [i, state] of routes.entries()) {
        if (state === "closed") continue;
        visit(routes.with(i, state === "enabled" ? "paused" : "enabled"), stage);
        if (state !== "never" && i < 2 && routes[1 - i] === "enabled")
          visit(routes.with(i, "closed"), stage);
      }
    }
    return [seen.size, stranded];
  };
  assert.deepEqual(
    explore(() => true),
    [156, 3],
  );
  assert.deepEqual(
    explore((routes) => routes.includes("enabled")),
    [153, 2],
  );
  assert.deepEqual(
    explore((routes) => routes.slice(0, 2).includes("enabled")),
    [147, 0],
  );
});

test("signed proof sizes compare the same paths before and after sharing the storage root", () => {
  const input = (name, data) =>
    decodeFunctionData({ abi: compiled(name, "Bridge").abi, data }).args;
  const cache = vector("cache");
  const [[r]] = input("IL2Dispatcher", cache.execute);
  assert.equal(r.rootCount, 3n);
  const applied = read("spec/protocol/bridge.json").proof.applied;
  const [origin, account, head, tail] = decodeAbiParameters(
    parseAbiParameters(applied),
    r.rootProof,
  );
  assert.equal(keccak256(r.rootProof), cache.rootVector.proofHash);
  assert.equal(size(r.rootProof), 2112);
  assert.equal(size(enc(applied, origin, account, head, [head[0], ...tail])), 2624);
  const b = input("IL2Outbox", vector("bootstrap").calldata)[3];
  assert.equal(b.values.length, 14);
  const paths = b.values.map((p, i) => (i === 0 ? p : [b.values[0][0], ...p]));
  const bytes = (v) => size(enc("bytes[],bytes[][]", b.account, v));
  assert.deepEqual([b.values.flat().length, paths.flat().length], [24, 37]);
  assert.deepEqual([bytes(paths), bytes(b.values)], [13888, 6400]);
  const { objects } = read("spec/testvectors/executor/static-discovery.json");
  const sizes = (path) => [
    ...new Set(
      Object.entries(objects)
        .filter(([key]) => key.startsWith(path))
        .map(([, v]) => size(v)),
    ),
  ];
  assert.deepEqual(sizes("v1/rootrefs/"), [192]);
  assert.deepEqual(sizes("v1/root-evidence/"), [512]);
  const roots = read("spec/testvectors/executor/root-proof.json");
  assert.deepEqual(
    roots.map((r) => 192 + 384 + 32 + 32 + size(r.encoded)),
    [704, 1280],
  );
});
