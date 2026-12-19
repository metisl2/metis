// Reference ABI construction independent of the SDK. static-discovery takes
// the isolated bridge gate directory, then derives H2 and cached calls with cast.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { execFileSync } from "node:child_process";
import {
  concatHex,
  decodeAbiParameters,
  encodeAbiParameters,
  keccak256,
  parseAbiParameters,
  stringToHex,
  toHex,
  zeroHash,
} from "viem";
import { emit, readVector } from "./reference.mjs";

const tag = (name) => keccak256(stringToHex("METIS_" + name + "_V1"));
const word = (x) => toHex(BigInt(x), { size: 32 });
const address = (x) => toHex(x, { size: 20 });
const hash = (...words) => keccak256(concatHex(words));
// The synthetic anchors use two BatchIDs. Even singleton records use the
// list transcript, with the count encoded as a big-endian ABI word.
const listCommitment = (end) =>
  hash(keccak256(stringToHex("METIS_BATCHES_V2")), word(2), word(1), word(end));
const encode = (types, ...args) => encodeAbiParameters(parseAbiParameters(types), args);
const treeID = (domain, instance, capacity) =>
  hash(tag("TREE_ID"), domain, instance, word(1), word(capacity), word(32));
const proof = (h, id, account = [], count = [], root = []) =>
  encode("(uint64,bytes32,bytes[],(bytes[],bytes[]))", [h, id, account, [count, root]]);
function descriptorDomain(d) {
  return hash(
    tag("SOURCE_DOMAIN"),
    word(d.sourceChainId),
    d.sourceNetworkInstanceId,
    word(d.targetChainId),
    d.targetNetworkInstanceId,
    d.outboxInstanceId,
    word(d.bridgeVersion),
    word(d.direction),
  );
}
function envelope(d, m, mappingServiceGasUnits) {
  const sourceDomain = descriptorDomain(d);
  const payload = m.assetId
    ? encode(
        "bytes32,uint32,uint8,uint256,address,address",
        m.assetId,
        m.mappingVersion,
        d.direction,
        BigInt(m.amount),
        m.recipient,
        m.refundRecipient,
      )
    : encode("(address,bytes,uint64)", [m.target, m.data, BigInt(m.targetGasLimit)]);
  const kind = m.assetId ? 1 : 2;
  const fee = [BigInt(m.feeVersion), BigInt(m.amountWei), 0n, 0n];
  const pack = () =>
    encode("(bytes32,uint64,address,uint8,(uint64,uint256,uint64,uint64),bytes)", [
      sourceDomain,
      BigInt(m.sourceNonce),
      m.sourceSender,
      kind,
      fee,
      payload,
    ]);
  if (d.direction === 0) {
    fee[2] = BigInt((pack().length - 2) / 2);
    fee[3] = BigInt(mappingServiceGasUnits ?? m.targetGasLimit);
  }
  const canonical = pack();
  const payloadHash = keccak256(
    encode(
      "bytes32,address,uint64,uint256,uint64,uint64,bytes",
      tag("MESSAGE_PAYLOAD"),
      m.sourceSender,
      ...fee,
      payload,
    ),
  );
  const messageID = hash(
    tag("MESSAGE_ID"),
    sourceDomain,
    word(m.sourceNonce),
    word(kind),
    payloadHash,
  );
  const leaf = keccak256(encode("bytes32,bytes", tag("IMT_LEAF"), canonical));
  const sourceKey = hash(tag("SOURCE_KEY"), sourceDomain, word(m.sourceSender));
  return { sourceDomain, canonical, messageID, leaf, sourceKey };
}
function vector(direction, asset) {
  const descriptor = {
    sourceChainId: "1",
    sourceNetworkInstanceId: word(2),
    targetChainId: "3",
    targetNetworkInstanceId: word(4),
    outboxInstanceId: word(5),
    bridgeVersion: 1,
    direction,
  };
  const sender = { sourceNonce: "7", sourceSender: address(8), feeVersion: "9", amountWei: "10" };
  const message = asset
    ? {
        ...sender,
        assetId: word(5),
        mappingVersion: 3,
        amount: String((1n << 96n) + 1n),
        recipient: address(11),
        refundRecipient: address(12),
      }
    : { ...sender, target: address(11), data: "0xaabbcc", targetGasLimit: "65537" };
  const mappingServiceGasUnits = asset ? "50000" : undefined;
  return {
    descriptor,
    message,
    mappingServiceGasUnits,
    ...envelope(descriptor, message, mappingServiceGasUnits),
  };
}
function discovery(work) {
  const read = (path) => readFileSync(join(work, path));
  const load = (path) => JSON.parse(read(path));
  const { GenericBridge: b } = load("source/manifest.json");
  const source = load("static-source-" + b.L2OutboxInstanceID + ".json");
  const { messageID, secondMessage } = load("static-history-result.json");
  const messageIDs = [messageID, secondMessage];
  const { tree, rootRef: first, rootIdentity: firstRoot } = load("static-manifest.json");
  const { rootRef: alternate } = load("static-alternate.json");
  const { rootRef: next, rootIdentity: nextRoot } = load("static-history-manifest.json");
  const objects = {};
  const copy = (path) => {
    objects[path] = toHex(read("static-stage/" + path));
    return objects[path];
  };
  for (const key of [first, alternate, next]) copy("v1/rootrefs/" + key + ".bin");
  copy("v1/roots/" + firstRoot + "/root.bin");
  const raw = copy("v1/roots/" + nextRoot + "/root.bin");
  const tuple = decodeAbiParameters(
    parseAbiParameters("bytes32,bytes32,uint32,uint64,uint64,uint64,uint64,uint64,bytes32"),
    raw,
  );
  assert.equal(hash(tag("ROOT_IDENTITY"), raw), nextRoot);
  assert.equal(source.bridgeVersion, 1);
  assert.equal(tuple[0], descriptorDomain(source));
  assert.equal(tuple[1], source.outboxInstanceId);
  assert.equal(tuple[2], source.bridgeVersion);
  assert.equal(treeID(tuple[0], source.outboxInstanceId, b.EpochCapacity), tree);
  const calls = ["activate", "extend-outbox"].map((step, i) => {
    const event = load(step + ".receipts.json")
      .flatMap((r) => r.Receipt.logs)
      .find(
        (log) =>
          log.topics[0] === keccak256(stringToHex("MessageAppended(bytes32,bytes32,uint64,bytes)")),
      );
    assert.equal(event.topics[1], messageIDs[i]);
    assert.equal(event.topics[2], tuple[0]);
    assert.equal(event.topics[3], word(i));
    const [canonical] = decodeAbiParameters(parseAbiParameters("bytes"), event.data);
    objects["v1/trees/" + tree + "/epochs/0/messages/" + i] = canonical;
    return canonical;
  });
  const leaves = calls.map((raw) => keccak256(encode("bytes32,bytes", tag("IMT_LEAF"), raw)));
  objects["v1/tiles/1/" + tree + "/0/0/0.p/2"] = concatHex(leaves);
  const zeroes = [zeroHash];
  for (let i = 1; i < 32; i++) zeroes.push(hash(zeroes[i - 1], zeroes[i - 1]));
  const digest = zeroes.slice(1).reduce((left, right) => hash(left, right), hash(...leaves));
  assert.equal(digest, tuple[8]);
  // An independent minimal H2 anchor exercises first use, then reversed cached ranges.
  const acceptedID = hash(
    tag("ACCEPTED"),
    zeroHash,
    zeroHash,
    listCommitment(2),
    word(7),
    word(2),
    zeroHash,
    zeroHash,
    word(2),
    zeroHash,
    zeroHash,
    word(1),
    tuple[0],
    digest,
    word(2),
  );
  function calldata(order, opening) {
    const ranges = order.map(
      (i) => "(0," + i + ",[" + calls[i] + "],[" + [leaves[1 - i], ...zeroes.slice(1)] + "])",
    );
    return execFileSync(
      "cast",
      [
        "calldata",
        "executeMessages((((bytes32,bytes32,uint32,uint64,uint64,uint64,uint64,uint64,bytes32),bytes)[],(uint32,uint64,bytes[],bytes32[])[]))",
        "([((" + tuple + ")," + opening + ")],[" + ranges + "])",
      ],
      { encoding: "utf8" },
    ).trim();
  }
  return {
    source,
    tree,
    first,
    alternate,
    next,
    firstRoot,
    nextRoot,
    messageIDs,
    objects,
    batch: {
      acceptedID,
      first: calldata([0, 1], proof(2, acceptedID)),
      cached: calldata([1, 0], "0x"),
    },
  };
}
function tiles() {
  const { next, nextRoot, tree, objects } = readVector("executor/static-discovery.json");
  const [, version, evidence] = decodeAbiParameters(
    parseAbiParameters("bytes32,uint32,bytes32"),
    objects["v1/rootrefs/" + next + ".bin"],
  );
  assert.equal(version, 1);
  function reference(format) {
    const raw = concatHex([nextRoot, word(format), evidence]);
    return { raw, id: hash(tag("ROOT_REF"), keccak256(raw)) };
  }
  // Same root, evidence and message commitments. Format 2 is unimplemented.
  const valid = reference(1);
  assert.equal(valid.id, next);
  return {
    tree,
    rootIdentity: nextRoot,
    evidence,
    full: "v1/tiles/1/" + tree + "/0/0/0",
    partial: "v1/tiles/1/" + tree + "/0/0/0.p/2",
    valid,
    unsupported: reference(2),
    badPadding: reference((1n << 32n) | 1n),
  };
}
function encodeRoot(r) {
  return concatHex(
    [
      r.sourceDomain,
      r.outboxInstanceId,
      r.bridgeVersion,
      r.epochCapacity,
      r.epoch,
      r.epochStartNonce,
      r.epochCount,
      r.rootGlobalCount,
      r.root,
    ].map(word),
  );
}
function stagedRoot() {
  const r = readVector("bridge/root.json").identity;
  const accepted = {
    H: 17,
    E: 13,
    BlockID: word(2),
    ConsensusRoot: word(3),
    ExecutionHash: word(4),
    ExecutionRoot: word(5),
    Outbox: { present: true, identity: r.sourceDomain, root: r.root, count: 6 },
    BatchCommitment: listCommitment(17),
    ProofConfigHash: word(7),
  };
  const record = concatHex([
    accepted.BatchCommitment,
    accepted.ProofConfigHash,
    word(17),
    word(2),
    word(3),
    word(13),
    word(4),
    word(5),
    word(1),
    r.sourceDomain,
    r.root,
    word(6),
  ]);
  const acceptedID = hash(tag("ACCEPTED"), zeroHash, word(1), record);
  const account = ["0xc20102", "0xc20304"],
    count = ["0xc105"],
    root = ["0xc20607"];
  const raw = encodeRoot(r);
  const rootIdentity = hash(tag("ROOT_IDENTITY"), raw);
  const opening = proof(accepted.H, acceptedID, account, count, root);
  const evidence = hash(tag("ROOT_EVIDENCE"), keccak256(opening));
  const ref = concatHex([rootIdentity, word(1), evidence]);
  const rootRef = hash(tag("ROOT_REF"), keccak256(ref));
  const manifest = {
    tree: treeID(r.sourceDomain, r.outboxInstanceId, r.epochCapacity),
    epoch: String(r.epoch),
    count: String(r.epochCount),
    tileFormatVersion: 1,
    rootIdentity,
    evidence,
    rootRef,
  };
  return {
    accepted,
    acceptedID,
    account,
    count,
    root,
    manifest,
    objects: {
      ["v1/roots/" + rootIdentity + "/root.bin"]: raw,
      ["v1/accepted/" + acceptedID + "/record.bin"]: record,
      ["v1/root-evidence/" + rootIdentity + "/" + evidence + ".bin"]: opening,
      ["v1/rootrefs/" + rootRef + ".bin"]: ref,
    },
  };
}
// Keep real account, code, storage and canonical receipt evidence together.
function replay(work, kind) {
  const load = (name) => JSON.parse(readFileSync(join(work, name + ".json")));
  const { rootVector, ...cache } = load("cache-vector");
  if (kind === "cache") return cache;
  if (kind === "bootstrap") {
    const { acceptedID } = load("fulu.accepted");
    // enableReceiving has sourceDomain, originIdentity and acceptedID as its first three fields.
    const [, , embedded] = decodeAbiParameters(
      parseAbiParameters("bytes32,bytes32,bytes32"),
      "0x" + cache.enable.slice(10),
    );
    assert.equal(embedded, acceptedID);
    return {
      acceptedID,
      calldata: cache.enable,
      origin: cache.initial,
      deployment: cache.deployment,
    };
  }
  for (const key of ["epochCapacity", "epoch", "epochStartNonce", "epochCount", "rootGlobalCount"])
    rootVector.identity[key] = BigInt(rootVector.identity[key]);
  assert.equal(rootVector.identity.bridgeVersion, 1);
  assert.equal(rootVector.id, hash(tag("ROOT_IDENTITY"), encodeRoot(rootVector.identity)));
  return rootVector;
}
switch (process.argv[2]) {
  case "cache":
  case "bootstrap":
  case "root":
    emit(replay(process.argv[3], process.argv[2]));
    break;
  case "asset":
  case "generic":
    emit([0, 1].map((i) => vector(i, process.argv[2] === "asset")));
    break;
  case "static-discovery":
    emit(discovery(process.argv[3]));
    break;
  case "tiles":
    emit(tiles());
    break;
  case "staged-root":
    emit(stagedRoot());
    break;
  default:
    throw Error(
      "expected generic, asset, root, cache, bootstrap, static-discovery, tiles or staged-root",
    );
}
