// Independent ABI reference. Only the Keccak primitive and hex conversion
// come from viem. Keep this file independent of contract artifacts and SDKs.
import assert from "node:assert/strict";
import { concatHex, keccak256, stringToHex, toHex } from "viem";
import { emit } from "./reference.mjs";

const word = (x) => toHex(BigInt(x), { size: 32 });
const addr = (x) => toHex(BigInt(x), { size: 20 });
const pack = (...v) => concatHex(v);
const hash = (...v) => keccak256(pack(...v));
const label = (name) => keccak256(stringToHex("METIS_" + name + "_V1"));
const selector = (sig) => keccak256(stringToHex(sig)).slice(0, 10);
const size = (raw) => (raw.length - 2) / 2;
const body = (raw) => pack(word(size(raw)), raw.padEnd(2 + Math.ceil(size(raw) / 32) * 64, "0"));
const dynamic = (heads, raw) => pack(...heads, word((heads.length + 1) * 32), body(raw));
const key = (k, p) => hash(word(k), word(p));
const max = (1n << 64n) - 1n;
const sender = addr(8);
const amount = (1n << 96n) + 1n;
const controller = "0x4200000000000000000000000000000000000010";
const reserve = "0x4200000000000000000000000000000000002100";
const environment = [2, 4, 21, 22, 23, 24, 25, 26, 27, reserve, 29].map(word);
const assetDomain = hash(label("ASSET_DOMAIN"), ...environment);
const registration = [31, 32, 3, 3, 18, 33, 34].map(word);
const funding = [35, 36, 37, 200, 210].map(word);
const ordinary = pack(label("ASSET_MAPPING"), assetDomain, word(3), ...registration);
const inherited = pack(
  label("LEGACY_MAPPING_APPROVAL"),
  assetDomain,
  word(4),
  ...registration,
  word(controller),
  word(38),
  ...funding,
);
assert.equal(size(ordinary), 320);
assert.equal(size(inherited), 544);
const commitment = hash(ordinary);
function descriptor(direction) {
  return {
    sourceChainId: direction ? "3" : "1",
    sourceNetworkInstanceId: word(direction ? 4 : 2),
    targetChainId: direction ? "1" : "3",
    targetNetworkInstanceId: word(direction ? 2 : 4),
    outboxInstanceId: word(direction ? 6 : 5),
    bridgeVersion: 1,
    direction,
  };
}
function source(d) {
  return hash(label("SOURCE_DOMAIN"), ...Object.values(d).map(word));
}
function vector(direction, asset, data = "0xaabbcc", nonce = 7n) {
  const d = descriptor(direction);
  const S = source(d);
  const messageType = asset ? 1 : 2;
  const message = {
    sourceNonce: String(nonce),
    sourceSender: sender,
    ...(asset
      ? {
          mappingCommitment: commitment,
          amount: String(amount),
          recipient: addr(11),
          refundRecipient: addr(12),
        }
      : { target: addr(11), data, targetGas: "65537" }),
  };
  const payload = asset
    ? pack(commitment, word(amount), word(11), word(12))
    : pack(word(11), word(96), word(65537), body(data));
  const heads = [word(sender), word(messageType)];
  const canonical = dynamic(heads, payload);
  const preimage = dynamic([label("MESSAGE_ID"), S, word(nonce), ...heads], payload);
  const messageID = hash(preimage);
  const event = {
    topics: [
      keccak256(stringToHex("MessageAppended(bytes32,uint64,address,uint8,bytes,uint64,uint256)")),
      messageID,
      word(nonce),
      word(sender),
    ],
    data: pack(word(messageType), word(128), word(9), word(10), body(payload)),
  };
  return {
    descriptor: d,
    message,
    sourceDomain: S,
    messageType,
    payload,
    canonical,
    preimage,
    messageID,
    leaf: messageID,
    sourceKey: hash(label("SOURCE_KEY"), S, word(sender)),
    event,
  };
}
function principal() {
  const actions = [];
  for (const [name, token, fund] of [
    ["ETH", 0, 24],
    ["ERC20", 31, 24],
    ["Native", reserve, reserve],
    ["BridgeAsset", 32, 32],
    ["BridgeAsset", 32, controller],
  ]) {
    for (const purpose of ["debit", "delivery", "refund"]) {
      const debit = purpose === "debit";
      const method = name === "BridgeAsset" ? (debit ? "burn" : "mint") : debit ? "lock" : "pay";
      const sig =
        method +
        name +
        (debit
          ? "(bytes32,bytes32,address,uint256)"
          : "(bytes32,uint8,(bytes32,uint256,address,address))");
      const id = vector(
        Number((name === "Native" || name === "BridgeAsset") === (purpose !== "delivery")),
        true,
      ).messageID;
      const preimage = pack(
        selector(sig).padEnd(66, "0"),
        id,
        commitment,
        ...(debit ? [] : [word(Number(purpose === "refund"))]),
        word(token),
        word(debit ? 8 : purpose === "refund" ? 12 : 11),
        word(amount),
      );
      const actionHash = hash(preimage);
      actions.push({
        sig,
        id,
        purpose,
        token: addr(token),
        fund: addr(fund),
        preimage,
        actionHash,
        pending: hash(word(fund), actionHash),
      });
    }
  }
  return actions;
}
function replace(raw, i, v) {
  return raw.slice(0, 2 + i * 64) + word(v).slice(2) + raw.slice(2 + (i + 1) * 64);
}
function wire() {
  const g = vector(0, false),
    a = vector(1, true);
  assert.equal(size(g.canonical), 288);
  assert.equal(size(a.canonical), 256);
  const bad = [
    ["tuple wrapper", pack(word(32), g.canonical)],
    ["wrong offset", replace(g.canonical, 2, 128)],
    ["zero sender", replace(g.canonical, 0, 0)],
    ["dirty address", replace(g.canonical, 0, 1n << 160n)],
    ["unknown type", replace(g.canonical, 1, 3)],
    ["invalid type", replace(g.canonical, 1, 0)],
    ["dirty enum", replace(g.canonical, 1, 258)],
    ["truncated", g.canonical.slice(0, -2)],
    ["trailing", pack(g.canonical, "0x00")],
    ["nonzero padding", g.canonical.slice(0, -2) + "01"],
    ["wrong data offset", replace(g.canonical, 5, 128)],
    ["zero gas", replace(g.canonical, 6, 0)],
    ["dirty gas", replace(g.canonical, 6, max + 1n)],
    ["zero target", replace(g.canonical, 4, 0)],
    ["zero commitment", replace(a.canonical, 4, 0)],
    ["zero principal", replace(a.canonical, 5, 0)],
    ["zero recipient", replace(a.canonical, 6, 0)],
    ["zero refund recipient", replace(a.canonical, 7, 0)],
  ].map(([reason, raw]) => ({ reason, raw }));
  const S = a.sourceDomain,
    id = a.messageID,
    tree = key(S, 0);
  const root = hash(id, vector(1, false, "0x", 8n).messageID);
  const checkpoint = pack(S, root, word(9));
  const record = pack(...[1, 2, 17, 4, 5, 13, 7, 8, 1, S, root, 9].map(word));
  const acceptedID = hash(label("ACCEPTED"), word(2), word(1), record);
  const proof = pack(word(17), acceptedID);
  const evidence = pack(record, word(416), body(proof));
  const evidenceID = hash(label("ROOT_EVIDENCE"), hash(evidence));
  const ref = pack(S, word(7), word(9), root, word(1), evidenceID);
  assert.equal(size(ref) + size(evidence), 704);
  return {
    environment,
    assetDomain,
    registration,
    ordinary,
    commitment,
    controller,
    controllerCodeHash: word(38),
    funding,
    inherited,
    approval: hash(inherited),
    salt: hash(label("BRIDGED_ERC20_CREATE2"), word(2), word(31)),
    principal: principal(),
    domains: Object.keys(g.descriptor).map((field, i) => {
      const d = { ...g.descriptor, [field]: [9, word(9), 9, word(9), word(9), 2, 1][i] };
      return {
        field,
        descriptor: d,
        domain: source(d),
        key: hash(label("SOURCE_KEY"), source(d), word(sender)),
      };
    }),
    limits: [0, 1, 31, 32, 33, 64, 65, 4096, 4097].map((n) => {
      const v = vector(0, false, "0x" + "ab".repeat(n));
      return {
        bytes: n,
        byteLimit: 4096,
        sendAllowed: n <= 4096,
        archiveLength: size(v.canonical),
        messageID: v.messageID,
      };
    }),
    maxNonce: vector(0, false, "0x", max),
    bad,
    slots: {
      domain: S,
      commitment,
      id,
      tree,
      header: word((1n << 127n) + 7n),
      root: key(1, BigInt(tree) + 1n),
      route: key(commitment, key(S, 1)),
      generic: key(S, 2),
      debit: key(id, 3),
      result: key(id, 0),
      cache: key(root, key(9, 3)),
    },
    words: {
      closed42: word(0x2a02),
      retired0: word(2),
      cancelledByRecipient: word(2),
      cancelledByRetirement: word(0x2a03),
      cancelledAtMax: word((max << 8n) + 3n),
      invalid: [5, 258, 260, 1n << 72n].map(word),
    },
    checkpoint,
    request: pack("0x71", checkpoint),
    static: {
      treeID: hash(label("TREE_ID"), S, word(7)),
      acceptedID,
      record,
      proof,
      evidence,
      evidenceID,
      ref,
      rootRefID: hash(label("ROOT_REF"), hash(ref)),
    },
  };
}
function ranges() {
  // Split the interval at the largest power of two strictly below its length.
  const leaf = word(1),
    memo = new Map([[1, leaf]]);
  function root(n) {
    if (!memo.has(n)) {
      const k = 2 ** Math.floor(Math.log2(n - 1));
      memo.set(n, hash(root(k), root(n - k)));
    }
    return memo.get(n);
  }
  function example(n, a, b) {
    const nodes = [];
    function visit(start, width, level) {
      const end = Math.min(start + 2 ** level, n);
      if (start >= n) return;
      if (start >= b || end <= a) {
        nodes.push({ level, start, node: root(end - start) });
        return;
      }
      if (level === 0) return;
      visit(start, width / 2, level - 1);
      visit(start + width / 2, width / 2, level - 1);
    }
    const h = Math.ceil(Math.log2(n));
    visit(0, 2 ** h, h);
    const aux = nodes.sort((u, v) => u.level - v.level || u.start - v.start).map((v) => v.node);
    return { n, start: a, width: b - a, root: root(n), aux };
  }
  const cases = [
    example(300, 0, 1),
    example(300, 299, 300),
    example(300, 0, 16),
    example(300, 284, 300),
    example(300, 0, 300),
  ];
  assert.deepEqual(
    cases.map((c) => c.aux.length),
    [9, 5, 5, 4, 0],
  );
  for (const n of [
    255,
    256,
    257,
    1025,
    65537,
    2 ** 24 + 1,
    2 ** 31 - 1,
    2 ** 31,
    2 ** 31 + 1,
    2 ** 32 - 1,
    2 ** 32,
  ]) {
    for (const w of [1, 3, 16]) cases.push(example(n, 0, w), example(n, n - w, n));
    const mid = Math.floor(n / 2);
    cases.push(example(n, mid - 1, mid + 1));
  }
  assert.equal(cases.at(-1).aux.length, 62);
  return { leaf, cases };
}
const kind = process.argv[2];
function epochRoot(start, n) {
  if (n === 0) return word(0);
  if (n === 1) return word(start + 1);
  const split = 2 ** Math.floor(Math.log2(n - 1));
  return hash(epochRoot(start, split), epochRoot(start + split, n - split));
}
if (kind === "root") {
  const g = vector(1, false, "0x", 8n),
    a = vector(1, true);
  const identity = {
    sourceDomain: a.sourceDomain,
    outboxInstanceId: a.descriptor.outboxInstanceId,
    bridgeVersion: 1,
    epochCapacity: 7,
    epoch: 1,
    epochStartNonce: 7,
    epochCount: 2,
    rootGlobalCount: 9,
    root: hash(a.messageID, g.messageID),
  };
  emit({
    identity,
    id: hash(label("ROOT_IDENTITY"), identity.sourceDomain, word(7), word(9), identity.root),
  });
} else if (kind === "message-status") {
  const messageID = vector(1, true).messageID;
  emit({
    messageID,
    slot: key(messageID, 0),
    status: {
      none: 0,
      succeeded: 1,
      cancelledByRecipient: 2,
      cancelledByRetirement: 3,
      disabled: 4,
    },
    terminal: [1, 2, 3],
  });
} else if (kind === "epoch")
  emit(
    [0, 1, 2, 3, 5, 7, 13, 255, 256, 257, 300].map((count) => ({
      count,
      root: epochRoot(0, count),
    })),
  );
else if (kind === "wire") emit(wire());
else if (kind === "ranges") emit(ranges());
else if (["asset", "generic"].includes(kind)) emit([0, 1].map((d) => vector(d, kind === "asset")));
else throw Error("expected epoch, wire, ranges, asset or generic");
