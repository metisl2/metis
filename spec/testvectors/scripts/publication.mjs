// Independent, synthetic anchors. The ordered calldata comes from Foundry.
import { readFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { concatHex, keccak256, stringToHex, toHex, zeroHash } from "viem";
import { emit, readVector } from "./reference.mjs";

const word = (x) => toHex(BigInt(x), { size: 32 });
const tag = (name) => keccak256(stringToHex("METIS_" + name + "_V1"));
const hash = (...words) => keccak256(concatHex(words));
const list = (end) => hash(keccak256(stringToHex("METIS_BATCHES_V2")), word(2), word(1), word(end));
const cast = (...args) => execFileSync("cast", args, { encoding: "utf8" }).trim();
const { identity: r } = readVector("bridge/root.json");
const S = r.sourceDomain;
const K = r.epochCapacity;
const tree = hash(tag("TREE_ID"), S, word(K));
const reference = (identity, format, evidence) => {
  const raw = concatHex([identity, word(format), evidence]);
  return { raw, id: hash(tag("ROOT_REF"), keccak256(raw)) };
};
function stage(H, R, root, staging = false) {
  const E = staging ? 13 : H;
  const accepted = {
    H,
    E,
    BlockID: word(staging ? 2 : 0),
    ConsensusRoot: word(staging ? 3 : 0),
    ExecutionHash: word(staging ? 4 : 0),
    ExecutionRoot: word(staging ? 5 : 0),
    Outbox: { present: true, identity: S, root, count: R },
    BatchCommitment: list(H),
    ProofConfigHash: word(7),
  };
  const record = concatHex([
    accepted.BatchCommitment,
    accepted.ProofConfigHash,
    word(H),
    accepted.BlockID,
    accepted.ConsensusRoot,
    word(E),
    accepted.ExecutionHash,
    accepted.ExecutionRoot,
    word(1),
    S,
    root,
    word(R),
  ]);
  const acceptedID = hash(tag("ACCEPTED"), zeroHash, word(staging ? 1 : 0), record);
  const opening = concatHex([word(H), acceptedID]);
  const payload = concatHex([record, word(416), word(64), opening]);
  const identity = concatHex([S, word(K), word(R), root]);
  const rootIdentity = hash(tag("ROOT_IDENTITY"), identity);
  const evidence = hash(tag("ROOT_EVIDENCE"), keccak256(payload));
  const { id: rootRef, raw: ref } = reference(identity, 1, evidence);
  const manifest = {
    tree,
    epoch: String(Math.floor((R - 1) / K)),
    count: String(((R - 1) % K) + 1),
    tileFormatVersion: 1,
    rootIdentity,
    evidence,
    rootRef,
  };
  const objects = {
    ["v1/rootrefs/" + rootRef + ".bin"]: ref,
    ["v1/root-evidence/" + evidence + ".bin"]: payload,
  };
  return { accepted, acceptedID, account: [], count: [], root: [], manifest, objects };
}

function discovery() {
  const msgs = readVector("bridge/generic.json");
  const selected = msgs.find((x) => x.descriptor.direction === 1);
  const source = {
    ...selected.descriptor,
    sourceChainId: Number(selected.descriptor.sourceChainId),
    targetChainId: Number(selected.descriptor.targetChainId),
  };
  // The same payload at two positions must yield different leaves.
  const messageIDs = [0, 1].map((i) =>
    keccak256(selected.preimage.slice(0, 130) + word(i).slice(2) + selected.preimage.slice(194)),
  );
  const first = stage(1, 1, messageIDs[0]),
    alternate = stage(3, 1, messageIDs[0]),
    next = stage(2, 2, hash(...messageIDs));
  const objects = { ...first.objects, ...alternate.objects, ...next.objects };
  for (const i of [0, 1])
    objects["v1/trees/" + tree + "/epochs/0/messages/" + i] = selected.canonical;
  objects["v1/tiles/1/" + tree + "/0/0/0.p/2"] = concatHex(messageIDs);
  function calldata(order, cold) {
    const ranges = order.map((i, pos) => {
      const opening = cold && !pos ? concatHex([word(2), next.acceptedID]) : "0x";
      return (
        "(2," +
        opening +
        "," +
        i +
        ",[(" +
        selected.message.sourceSender +
        ",2," +
        selected.payload +
        ")],[" +
        messageIDs[1 - i] +
        "])"
      );
    });
    return cast(
      "calldata",
      "executeMessages((uint64,bytes,uint64,(address,uint8,bytes)[],bytes32[])[],uint64,bool)",
      "[" + ranges + "]",
      "0",
      "false",
    );
  }
  return {
    source,
    tree,
    first: first.manifest.rootRef,
    alternate: alternate.manifest.rootRef,
    next: next.manifest.rootRef,
    firstRoot: first.manifest.rootIdentity,
    nextRoot: next.manifest.rootIdentity,
    messageIDs,
    objects,
    batch: {
      acceptedID: next.acceptedID,
      first: calldata([0, 1], true),
      cached: calldata([1, 0], false),
    },
  };
}
function tiles() {
  const { next, nextRoot, objects } = readVector("executor/static-discovery.json");
  const raw = objects["v1/rootrefs/" + next + ".bin"];
  const identity = raw.slice(0, 258),
    evidence = "0x" + raw.slice(-64);
  return {
    tree,
    rootIdentity: nextRoot,
    evidence,
    full: "v1/tiles/1/" + tree + "/0/0/0",
    partial: "v1/tiles/1/" + tree + "/0/0/0.p/2",
    valid: reference(identity, 1, evidence),
    unsupported: reference(identity, 2, evidence),
    badPadding: reference(identity, (1n << 32n) + 1n, evidence),
  };
}
function proof() {
  const height = 1200,
    acceptedID = "0x" + "11".repeat(32);
  return [false, true].map((historical) => {
    const outboxAccount = historical ? ["0x010203", "0x1234"] : [];
    const tree = historical ? { count: ["0xab"], root: ["0xabcdef"] } : { count: [], root: [] };
    const encoded = historical
      ? cast(
          "abi-encode",
          "f(uint64,bytes32,bytes[],bytes[],bytes[])",
          String(height),
          acceptedID,
          "[0x010203,0x1234]",
          "[0xab]",
          "[0xabcdef]",
        )
      : concatHex([word(height), acceptedID]);
    return { height, acceptedID, outboxAccount, tree, encoded, digest: keccak256(encoded) };
  });
}
function standardRepresentation() {
  const l1Network = word(1),
    underlying = toHex(0xcafe, { size: 20 }),
    name = "Fresh",
    symbol = "F",
    decimals = 6;
  const factory = "0x4e59b44847b379578588920cA78FbF26c0B4956C";
  const salt = hash(tag("BRIDGED_ERC20_CREATE2"), l1Network, word(underlying));
  const artifact = JSON.parse(
    readFileSync(
      new URL("../../../contracts/out/BridgedERC20.sol/BridgedERC20.json", import.meta.url),
    ),
  );
  const initCodeHash = hash(
    artifact.bytecode.object,
    cast(
      "abi-encode",
      "f(address,string,string,uint8)",
      underlying,
      name,
      symbol,
      String(decimals),
    ),
  );
  const address = cast("to-checksum", "0x" + hash("0xff", factory, salt, initCodeHash).slice(-40));
  return { l1Network, underlying, name, symbol, decimals, factory, salt, initCodeHash, address };
}
switch (process.argv[2]) {
  case "standard-representation":
    emit(standardRepresentation());
    break;
  case "static-discovery":
    emit(discovery());
    break;
  case "tiles":
    emit(tiles());
    break;
  case "staged-root":
    emit(stage(17, r.rootGlobalCount, r.root, true));
    break;
  case "root-proof":
    emit(proof());
    break;
  default:
    throw Error(
      "expected static-discovery, staged-root, root-proof, standard-representation or tiles",
    );
}
