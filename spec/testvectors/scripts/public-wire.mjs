// Independent public-network identity for the development profile.
import { readFileSync } from "node:fs";
import { privateKeyToAccount } from "viem/accounts";
import { emit, keccak, uintLE, readVector } from "./reference.mjs";

const { Instance: instance, ChainID: chainId } = JSON.parse(
  readFileSync("spec/genesis/manifest.json"),
);
const signer = privateKeyToAccount("0x" + "3".padStart(64, "0"));
const envelope = await signer.signTransaction({
  chainId,
  nonce: 1,
  type: "eip1559",
  gas: 5000000n,
  maxPriorityFeePerGas: 6n,
  maxFeePerGas: 3000000000n,
  value: 17n,
  to: "0x0000000000000000000000000000000000001234",
});
const raw = Buffer.from(envelope.slice(2), "hex");
const { GenesisBlockID: consensusGenesis, ExecutionBlockHash: executionGenesis } = JSON.parse(
  readFileSync("spec/genesis/commitments.json"),
);
const topic =
  "/metis/" +
  [instance, consensusGenesis, executionGenesis].map((x) => x.slice(2)).join("/") +
  "/public/tx/1";
const domain = Buffer.alloc(32);
domain.write("METIS_GOSSIP_MESSAGE");
const notice = readVector("recovery_notice.json").valid[0].fields;
const auction = "0x" + Buffer.from(notice.AuctionId).toString("hex");
const selection = "0x" + Buffer.from(notice.SelectionId).toString("hex");
const ref = Buffer.concat([
  uintLE(notice.H, 8),
  Buffer.from(notice.AuctionId),
  Buffer.from(notice.SelectionId),
  uintLE(notice.RecoveryRound, 8),
]);
const recoveryRoot = readVector("delivery-recovery.json").valid.find(
  (v) => v.name === "first",
).root;
const inventory = Buffer.concat([Buffer.from(recoveryRoot, "hex"), uintLE(36, 4), ref]);
const auctionTopic = topic.replace("/tx/1", "/auction/1");
function messageID(name, data) {
  return (
    "0x" +
    keccak(
      Buffer.concat([
        domain,
        Buffer.from(instance.slice(2), "hex"),
        uintLE(Buffer.byteLength(name), 4),
        Buffer.from(name),
        data,
      ]),
    )
  );
}
// Assemble the signed replay and publication layouts independently of the node codec.
const signedRecord = Buffer.from("01020304", "hex");
const l1Source = Buffer.from("050607", "hex");
const replaySSZ = Buffer.concat([
  uintLE(8, 4),
  uintLE(8 + signedRecord.length, 4),
  signedRecord,
  l1Source,
]);
const peer = Buffer.from("08090a", "hex");
const routeRecord = Buffer.concat([
  Buffer.from(instance.slice(2), "hex"),
  uintLE(1, 1),
  uintLE(0, 8),
  Buffer.alloc(32, 0x0b),
  uintLE(93, 4),
  uintLE(30, 8),
  uintLE(150, 8),
  peer,
]);
const signature = Buffer.from("0c0d0e", "hex");
const route = Buffer.concat([
  uintLE(8, 4),
  uintLE(8 + routeRecord.length, 4),
  routeRecord,
  signature,
]);
const publication = Buffer.concat([uintLE(8, 4), uintLE(8 + route.length, 4), route, replaySSZ]);
const replayKind = 5;
const contentDomain = Buffer.alloc(32);
contentDomain.write("METIS_WIRE_CONTENT");
const replayHash = keccak(
  Buffer.concat([
    contentDomain,
    Buffer.from(instance.slice(2), "hex"),
    uintLE(replayKind, 2),
    uintLE(1, 2),
    replaySSZ,
  ]),
);

// All signed headers remain servable after pruning witnesses at H2 through H15.
emit({
  roleRoutesSSZ: "0x" + Buffer.concat([uintLE(4, 4), uintLE(4, 4), route]).toString("hex"),
  historyPage: {
    start: 1,
    count: 16,
    pruned: [2, 15],
    firstSSZ: "0x" + uintLE(1, 8).toString("hex"),
    headersOffsetSSZ: "0x" + uintLE(164, 4).toString("hex"),
  },
  signedReplay: {
    record: "0x" + signedRecord.toString("hex"),
    source: "0x" + l1Source.toString("hex"),
    ssz: "0x" + replaySSZ.toString("hex"),
    contentKind: replayKind,
    contentHash: "0x" + replayHash,
    publicationSSZ: "0x" + publication.toString("hex"),
  },
  archiveWitnessRelay: {
    height: 7,
    alternateSSZ:
      "0x" + Buffer.concat([uintLE(129, 1), uintLE(5, 4), uintLE(7, 8)]).toString("hex"),
    ssz: "0x" + Buffer.concat([uintLE(1, 1), uintLE(5, 4), uintLE(7, 8)]).toString("hex"),
  },
  instance,
  consensusGenesis,
  executionGenesis,
  topic,
  envelope,
  transactionHash: "0x" + keccak(raw),
  messageID: messageID(topic, raw),
  active: {
    height: notice.H,
    auction,
    selection,
    round: notice.RecoveryRound,
    ssz: "0x" + ref.toString("hex"),
    recoveryRoot: "0x" + recoveryRoot,
    inventorySSZ: "0x" + inventory.toString("hex"),
    topic: auctionTopic,
    messageID: messageID(auctionTopic, ref),
  },
});
