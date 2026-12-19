// Construct an unsigned L2 enableReceiving transaction from archived EIP-1186 openings.
import { readFileSync } from "node:fs";
import { encodeFunctionData, toHex } from "viem";
import { acceptedSlots } from "../da/accepted-layout.mjs";
import { parseProtocolJSON } from "../da/protocol-json.mjs";

const [evidenceFile, originIdentity, acceptedID, domain] = process.argv.slice(2);
if (!evidenceFile || !originIdentity || !acceptedID || !domain)
  throw Error(
    "usage: node tools/bridge/prepare-receive.mjs EVIDENCE ORIGIN_ID ACCEPTED_ID SOURCE_DOMAIN",
  );
const evidence = parseProtocolJSON(readFileSync(evidenceFile));
const load = (path) => JSON.parse(readFileSync(new URL(path, import.meta.url)));
const { abi } = load("../../contracts/out/L2BridgeDispatcher.sol/L2BridgeDispatcher.json");
const protocol = load("../../spec/protocol/v1.json");
const positions = acceptedSlots(evidence.Height);
const slots = new Map(evidence.Proxy.storageProof.map((entry) => [BigInt(entry.key), entry]));
const opening = (key) => {
  const hit = slots.get(BigInt(key));
  if (!hit) throw Error("missing historical storage opening for " + key);
  return hit;
};
const words = positions.record.map((key) => BigInt(opening(key).value));
const word = (i) => toHex(words[i], { size: 32 });
if (words[8] > 1n) throw Error("invalid Outbox presence");
const record = {
  batchCommitment: word(0),
  proofConfigHash: word(1),
  postAnchor: {
    consensusHeight: words[2],
    consensusBlockID: word(3),
    consensusStateRoot: word(4),
    executionHeight: words[5],
    executionBlockHash: word(6),
    executionStateRoot: word(7),
    outbox: { present: words[8] === 1n, identity: word(9), root: word(10), count: words[11] },
  },
};
const proof = {
  account: evidence.Proxy.accountProof,
  config: positions.config.map((key) => opening(key).proof),
  record: positions.record.map((key) => opening(key).proof),
};
console.log(
  JSON.stringify({
    to: protocol.SystemAddresses.L2BridgeDispatcher,
    data: encodeFunctionData({
      abi,
      functionName: "enableReceiving",
      args: [domain, originIdentity, acceptedID, record, proof],
    }),
  }),
);
