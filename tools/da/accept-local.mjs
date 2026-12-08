import { beaconPreset } from "../l1/preset.mjs";
// Pin a native replay result on the isolated development verifier, then submit as the separate Prover.
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import { blobHashCommitment, publicationCarrier, publicationCover } from "./publication-cover.mjs";
import { verifyRangeHistory } from "./range-history.mjs";
import { saveTask } from "../genesis/registration-task.mjs";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  encodeFunctionData,
  encodeAbiParameters,
  http,
  keccak256,
  parseAbiParameters,
  parseEventLogs,
  stringToHex,
  slice,
  size,
} from "viem";
import { mnemonicToAccount } from "viem/accounts";
const [work, name, fork = name, resume] = process.argv.slice(2);
const json = (p) => parseProtocolJSON(readFileSync(p));
const load = (p) => json(join(work, p));
const { el0 } = json(process.env.METIS_L1_SOURCES ?? join(work, "sources.json"));
const route = load("route.json");
const chain = defineChain({
  id: 754157,
  name: "Settlement development",
  nativeCurrency: { name: "ETH", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [el0] } },
});
const reader = createPublicClient({ chain, transport: http(el0) });
const wallet = createWalletClient({ chain, transport: http(el0) });
const account = (i) =>
  mnemonicToAccount("test test test test test test test test test test test junk", {
    addressIndex: i,
  });
const abi = (n) => json("contracts/out/" + n + ".sol/" + n + ".json").abi;
const settlement = { address: route.address, abi: abi("L1Settlement") };
const { Target, Prepared, Parent, Post, ParentOutbox, PostOutbox, Openings } = load(
  name + ".inputs.json",
);
const m = Prepared.Manifest;
const hashes = Prepared.BlobVersionedHashes;
assert.equal(blobHashCommitment(hashes), m.blobHashesCommitment);
assert.equal(Target.Instance, route.instance);
assert.equal(Target.Profile, route.settlementProfile);
assert.equal(Target.Address.toLowerCase(), route.address.toLowerCase());
assert.equal(Target.GenesisHash, route.genesisHash);
assert.equal(Number(Target.ChainID), chain.id);
const anchor = (h, outbox) => ({
  consensusHeight: BigInt(h.H),
  consensusBlockID: h.BlockID,
  consensusStateRoot: h.ConsensusRoot,
  executionHeight: BigInt(h.E),
  executionBlockHash: h.ExecutionHash,
  executionStateRoot: h.ExecutionRoot,
  outbox: { ...outbox, count: BigInt(outbox.count) },
});
const read = (functionName, args = []) =>
  reader.readContract({ ...settlement, functionName, args });
const registration = load(
  resume === "--resume" ? name + ".checkpoint.json" : "window/settlement-" + fork + ".json",
);
await verifyRangeHistory(work, name, load(name + ".inputs.json").Facts, registration);
const checkpoint = registration.id;
const positions = Openings.map(({ Z, Y }, i) => [i, hashes[i], Z, Y]);
const domain = (s) => keccak256(stringToHex(s));
const values = {
  network: m.networkInstanceId,
  instance: route.instance,
  profile: Target.Profile,
  batch: Prepared.ID,
  replay: m.replayCommitment,
  openings: keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,(uint32,bytes32,bytes32,bytes32)[]"), [
      domain("METIS_OPENINGS_V1"),
      positions,
    ]),
  ),
  historyCheckpointID: checkpoint,
  parent: anchor(Parent, ParentOutbox),
  post: anchor(Post, PostOutbox),
};
const previous =
  resume === "--resume"
    ? await reader.getContractEvents({
        ...settlement,
        eventName: "RangeAccepted",
        args: { batch: Prepared.ID },
        fromBlock: BigInt(route.fromBlock),
        strict: true,
      })
    : [];
assert(previous.length <= 1);
if (!previous.length) assert.deepEqual(await read("currentAnchor"), values.parent);
const types = settlement.abi.find((v) => v.name === "acceptRange").inputs;
const valuesType = {
  type: "tuple",
  components: [
    ...["network", "instance", "profile", "batch", "replay", "openings", "historyCheckpointID"].map(
      (name) => ({ type: "bytes32", name }),
    ),
    { ...types[4], name: "parent" },
    types[4],
  ],
};
const publicValues = encodeAbiParameters([valuesType], [values]);
const proof = keccak256(publicValues);
async function send(contract, signer, functionName, args) {
  const hash = await wallet.writeContract({
    ...contract,
    account: account(signer),
    functionName,
    args,
  });
  const receipt = await reader.waitForTransactionReceipt({
    hash,
    pollingInterval: 500,
    timeout: 120000,
  });
  assert.equal(receipt.status, "success");
  return receipt;
}
if (!previous.length)
  await send({ address: route.rangeVerifier, abi: abi("DevelopmentProofFixtures") }, 0, "pin", [
    publicValues,
    proof,
  ]);
const compressedKzgBytes = 48;
const abiWordBytes = 32;
const openings = Openings.map(({ Z, Y, Commitment, Proof }) => {
  assert.equal(size(Commitment), compressedKzgBytes);
  assert.equal(size(Proof), compressedKzgBytes);
  return {
    z: Z,
    y: Y,
    commitmentHi: slice(Commitment, 0, abiWordBytes),
    commitmentLo: slice(Commitment, abiWordBytes),
    proofHi: slice(Proof, 0, abiWordBytes),
    proofLo: slice(Proof, abiWordBytes),
  };
});
const publications = await reader.getContractEvents({
  ...settlement,
  eventName: "DAPublished",
  args: { batchID: Prepared.ID },
  fromBlock: BigInt(route.fromBlock),
  toBlock: "latest",
  strict: true,
});
const carriers = await Promise.all(
  publications.map(async (log) =>
    publicationCarrier(
      route.instance,
      log,
      await reader.getTransaction({ hash: log.transactionHash }),
    ),
  ),
);
const cover = previous.length
  ? previous[0].args.publicationIDs.map((id) =>
      carriers.find((carrier) => carrier.args.publicationID === id),
    )
  : publicationCover(hashes, carriers);
assert.ok(
  cover?.every(Boolean) && publicationCover(hashes, cover),
  "incomplete canonical publication coverage",
);
const lengths = cover.map((event) => event.args.versionedHashes.length);
const args = [m, lengths, openings, checkpoint, values.post, proof];
const receipt = previous.length
  ? await reader.getTransactionReceipt({ hash: previous[0].transactionHash })
  : await send(settlement, 1, "acceptRange", args);
const [acceptance] = parseEventLogs({
  abi: settlement.abi,
  eventName: "RangeAccepted",
  logs: receipt.logs.filter((log) => log.address.toLowerCase() === route.address.toLowerCase()),
  strict: true,
});
assert.deepEqual(
  acceptance.args.publicationIDs,
  cover.map((entry) => entry.args.publicationID),
);
assert.deepEqual(acceptance.args.parent, values.parent);
assert.deepEqual(acceptance.args.post, values.post);
const included = await reader.getTransaction({ hash: receipt.transactionHash });
if (previous.length) {
  assert.equal(
    included.input,
    encodeFunctionData({ abi: settlement.abi, functionName: "acceptRange", args }),
  );
}
const [record, id] = await read("readAcceptedRecord", [m.endHeight]);
assert.deepEqual(record.postAnchor, values.post);
const acceptedID = keccak256(
  encodeAbiParameters(
    [...parseAbiParameters("bytes32,bytes32,bytes32,bytes32,bytes32"), types[4]],
    [
      domain("METIS_ACCEPTED_V1"),
      values.network,
      values.instance,
      Prepared.ID,
      values.profile,
      values.post,
    ],
  ),
);
assert.equal(id, acceptedID);
const block = await reader.getBlock({ blockHash: receipt.blockHash });
const authority = load("source/authority.json");
const slot =
  (block.timestamp - BigInt(authority.beaconGenesis.genesis_time)) / BigInt(authority.slotSeconds);
assert.equal(
  slot >= BigInt(beaconPreset(authority.preset).slotsPerEpoch) * BigInt(authority.gloasEpoch),
  fork === "gloas",
);
saveTask(
  join(work, name + ".accepted.json"),
  {
    acceptedID,
    publicValues,
    publications: cover.map(({ args, blockHash, transactionHash }) => ({
      ...args,
      blockHash,
      transactionHash,
    })),
    proof,
    checkpoint,
    blockHash: block.hash,
    transactionHash: receipt.transactionHash,
    nonce: included.nonce,
    calldataBytes: size(included.input),
    proofBytes: size(proof),
    gasUsed: receipt.gasUsed,
    blockGasLimit: block.gasLimit,
    openingCount: openings.length,
    publicationCount: cover.length,
    slot: String(slot),
    height: m.endHeight,
  },
  stringifyProtocolJSON,
);
