import { beaconPreset } from "../l1/preset.mjs";
// Pin a native replay result on the isolated development verifier, then submit as the separate Prover.
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import { blobHashRoot } from "./blob-coverage.mjs";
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
const { Target, Prepared, Parent, Post, ParentOutbox, PostOutbox } = load(name + ".inputs.json");
const m = Prepared.Manifest;
const hashes = Prepared.BlobVersionedHashes;
assert.equal(blobHashRoot(hashes), m.blobHashesRoot);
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
const domain = (s) => keccak256(stringToHex(s));
const values = {
  network: m.networkInstanceId,
  instance: route.instance,
  profile: Target.Profile,
  batch: Prepared.ID,
  replay: m.replayCommitment,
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
// The claim is what the prover supplies, with the name of the proof configuration its proof was made under. The
// contract derives the rest of the public values from its own state.
const configName = keccak256(stringToHex("metis_genesis_proof_config"));
const claimType = settlement.abi
  .find((v) => v.name === "acceptRange")
  .inputs.find((v) => v.name === "claim");
const anchorType = claimType.components.find((v) => v.name === "post");
const claim = {
  // One Batch: its ID is the commitment the proof's public values carry.
  batches: [values.batch],
  replay: values.replay,
  historyCheckpointID: checkpoint,
  post: values.post,
};
const valuesType = {
  type: "tuple",
  components: [
    ...["network", "instance", "profile", "batch", "replay", "historyCheckpointID"].map((name) => ({
      type: "bytes32",
      name,
    })),
    { ...anchorType, name: "parent" },
    anchorType,
  ],
};
const publicValues = encodeAbiParameters([valuesType], [values]);
// The proof commits the public values with the settlement's address and the configuration's rollup configuration
// hash and child program key commitments. The genesis configuration is not retired on a local network.
const config = await read("proofConfigs", [configName]);
const word = (name) => ({ type: "bytes32", name });
const proofValues = encodeAbiParameters(
  [
    {
      type: "tuple",
      components: [
        word("network"),
        word("instance"),
        { type: "address", name: "settlement" },
        ...["profile", "batch", "replay", "historyCheckpointID"].map(word),
        ...[
          "rollupConfigHash",
          "rangeVkeyCommitment",
          "daVkeyCommitment",
          "signatureVkeyCommitment",
        ].map(word),
        { ...anchorType, name: "parent" },
        anchorType,
      ],
    },
  ],
  [{ ...values, ...config, settlement: route.address }],
);
if (!previous.length)
  assert.equal(await read("proofPublicValues", [configName, claim]), proofValues);
const proof = keccak256(proofValues);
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
    proofValues,
    proof,
  ]);
// The development verifier does not check publication. A real proof reads this bitmap under the checkpoint.
assert.equal(await read("publishedBitmap", [Prepared.ID]), (1n << BigInt(hashes.length)) - 1n);
const args = [configName, claim, proof];
const receipt = previous.length
  ? await reader.getTransactionReceipt({ hash: previous[0].transactionHash })
  : await send(settlement, 1, "acceptRange", args);
const [acceptance] = parseEventLogs({
  abi: settlement.abi,
  eventName: "RangeAccepted",
  logs: receipt.logs.filter((log) => log.address.toLowerCase() === route.address.toLowerCase()),
  strict: true,
});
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
    [...parseAbiParameters("bytes32,bytes32,bytes32,bytes32,bytes32"), anchorType],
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
    proofValues,
    proof,
    checkpoint,
    blockHash: block.hash,
    transactionHash: receipt.transactionHash,
    nonce: included.nonce,
    calldataBytes: size(included.input),
    proofBytes: size(proof),
    gasUsed: receipt.gasUsed,
    blockGasLimit: block.gasLimit,
    slot: String(slot),
    height: m.endHeight,
  },
  stringifyProtocolJSON,
);
