// Package signed history, unsigned carriers and receipts from finalized publication evidence.
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { create } from "tar";
import {
  decodeEventLog,
  decodeFunctionData,
  encodeFunctionData,
  keccak256,
  size,
  sliceHex,
  toFunctionSelector,
} from "viem";
import { checkHistoryCheckpoint, historyRules } from "../genesis/checkpoint.mjs";
import { batchCommitment } from "@metisl2/sdk/settlement";
import { checkedEvent, evidenceTransaction, compareLogs } from "./publication-events.mjs";
import { blobGroupProof, groupBounds, groupCount } from "./blob-coverage.mjs";
import { batchID, encodeManifest, metadataCommitment } from "./manifest.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";
import { readVerifiedInputs } from "./verified-inputs.mjs";

const [work, mode, firstBlobs = "256"] = process.argv.slice(2);
const json = (file) => parseProtocolJSON(readFileSync(join(work, file)));
const multi = mode === "capacity-range";
const capacity = mode === "capacity" || multi;
assert.ok(capacity || mode === "maximum-recovery");
const last = multi ? "capacity" : capacity ? "tail" : "maximum";
const report = capacity ? "da-recovered.json" : "recovered.json";
const finalized = json(report);
const tail = json(last + ".accepted.json");
assert.equal(finalized.Gap ?? null, null);
assert.deepEqual(finalized.CommonHead, json(capacity ? "backlog-head.json" : "head.json"));
assert.equal(finalized.TargetAcceptedID, tail.acceptedID);
assert.equal(finalized.VerifiedThrough, tail.height);
const abi = JSON.parse(
  readFileSync("contracts/out/L1Settlement.sol/L1Settlement.json", "utf8"),
).abi;
const selector = (name) =>
  toFunctionSelector(abi.find((item) => item.type === "function" && item.name === name));
const publishDA = selector("publishDA");
const acceptRange = selector("acceptRange");
// Retain public deployment bindings without packaging private endpoints,
// signing material or the later checkpoint used to prove finality.
const auth = json("source/authority.json");
const deployment = json("settlement-deployment/addresses.json");
const { config, genesisBindings } = json("settlement-deployment/plan.json");
const route = {
  address: deployment.contracts.Settlement.address,
  network: deployment.network,
  instance: genesisBindings.SettlementInstance,
  registry: deployment.contracts.HistoryRegistry.address,
  registryCodeHash: deployment.contracts.HistoryRegistry.codeHash,
  historyInstance: config.historyInstance,
  genesisHash: deployment.genesisHash,
};
// These approval checks concern the deployment only. Each range below
// selects its own rules by the proven checkpoint version.
const initial = historyRules(auth, route.genesisHash, config.historyVersion);
assert.equal(initial.gloasEpoch, BigInt(config.gloasEpoch));
assert.equal(initial.slotsPerEpoch, config.slotsPerEpoch);
const live = json("route.json");
for (const field of ["address", "registry"])
  assert.equal(route[field].toLowerCase(), live[field].toLowerCase());
for (const field of ["network", "instance", "registryCodeHash", "historyInstance", "genesisHash"])
  assert.equal(route[field], live[field]);
const files = [report, "history-route.json"];
const expected = [];
if (capacity) {
  assert.ok(firstBlobs === "256" || (multi && firstBlobs === "133"));
  const firstHeight = firstBlobs === "133" ? 39 : 69;
  const first = [1, firstHeight, Number(firstBlobs)];
  const next = [firstHeight + 1, firstHeight + 1, 1];
  assert.equal(tail.height, firstHeight + 1);
  if (!multi) expected.push({ name: "gloas", batches: [first] });
  expected.push({ name: last, batches: multi ? [first, next] : [next] });
  for (let h = 1; h <= tail.height; h++) {
    for (const suffix of ["ssz", "witness.rlp", "header.rlp"]) files.push(`history/${h}.${suffix}`);
  }
} else {
  files.push("maximum.json");
  const finalStart = json("maximum.batch.json").Manifest.startHeight;
  for (let h = 0; h + 1 < finalStart;) {
    const name = "parent-" + h;
    const m = json(name + ".batch.json").Manifest;
    assert.equal(m.startHeight, h + 1);
    assert.ok(m.endHeight >= m.startHeight && m.endHeight < finalStart);
    expected.push({ name });
    h = m.endHeight;
  }
  expected.push({ name: last });
}
const evidence = "publication-evidence-" + last;
const ranges = json(join(evidence, "publications.json")).Ranges;
assert.equal(expected.length, ranges.length);
for (const { name, batches } of expected) {
  files.push(name + ".inputs.json", name + ".blobs");
  if (!capacity) files.push(name + ".batch.json");
  const accepted = json(name + ".accepted.json");
  const range = ranges.find(({ Accept }) => Accept.topics[1] === accepted.acceptedID);
  assert.ok(range);
  const log = range.Accept;
  const block = json(join(evidence, BigInt(log.blockNumber) + ".block.json"));
  const { tx: acceptance, receipt } = evidenceTransaction(log, block);
  assert.equal(log.address.toLowerCase(), route.address.toLowerCase());
  assert.equal(receipt.transactionHash, accepted.transactionHash);
  assert.equal(receipt.blockHash, accepted.blockHash);
  // The settlement claim references the ordered publication IDs only.
  // The registering transaction always carries the complete Manifest.
  const { inputs, blobCount } = readVerifiedInputs(work, name, route.network);
  const { Prepared, BatchCommitment, ReplayCommitment, RangePublicationCommitment, Range } = inputs;
  if (capacity) {
    assert.deepEqual(
      Prepared.map(({ Manifest, BlobVersionedHashes }) => [
        Manifest.startHeight,
        Manifest.endHeight,
        BlobVersionedHashes.length,
      ]),
      batches,
    );
  } else {
    assert.deepEqual(Prepared, [json(name + ".batch.json")]);
  }
  const ids = Prepared.map((p) => p.ID);
  assert.equal(batchCommitment(ids), BatchCommitment);
  assert.equal(log.topics[2], BatchCommitment);
  const event = decodeEventLog({ abi, topics: log.topics, data: log.data });
  assert.equal(event.eventName, "RangeAccepted");
  assert.deepEqual(event.args.batches, ids);
  assert.equal(event.args.proofConfigHash, accepted.proofConfigHash);
  assert.equal(size(accepted.publicValues), 896);
  assert.equal(sliceHex(accepted.publicValues, 64, 96), accepted.proofConfigHash);
  assert.equal(sliceHex(accepted.publicValues, 128, 160), BatchCommitment);
  assert.equal(sliceHex(accepted.publicValues, 160, 192), ReplayCommitment);
  assert.equal(sliceHex(accepted.publicValues, 192, 224), RangePublicationCommitment);
  assert.equal(sliceHex(accepted.publicValues, 0, 32), route.network);
  assert.equal(sliceHex(accepted.publicValues, 32, 64), route.instance);
  assert.equal(sliceHex(accepted.publicValues, 224, 256), accepted.checkpoint);
  const rules = checkHistoryCheckpoint(
    { id: accepted.checkpoint, registration: accepted.historyCheckpoint },
    route,
    auth,
  );
  assert.equal(accepted.registeredHistoryVersion, rules.version);
  assert.equal(keccak256(accepted.publicValues), accepted.proof);
  assert.equal(sliceHex(acceptance.input, 0, 4), acceptRange);
  const {
    args: [configHash, claim, proof],
  } = decodeFunctionData({ abi, data: acceptance.input });
  assert.equal(configHash, accepted.proofConfigHash);
  assert.equal(proof, accepted.proof);
  assert.deepEqual(claim, {
    batches: ids,
    range: Range,
    replayCommitment: ReplayCommitment,
    historyCheckpointID: accepted.checkpoint,
    post: event.args.post,
  });
  assert.equal(accepted.blobCount, blobCount);
  assert.equal(accepted.proofBytes, size(accepted.proof));
  assert.equal(accepted.calldataBytes, size(acceptance.input));
  assert.equal(
    accepted.calldataBytes,
    4 + 32 * (19 + ids.length + Math.ceil(accepted.proofBytes / 32)),
  );
  assert.equal(range.Batches.length, ids.length);
  const calls = {
    registrations: range.Batches.map((b) => b.Register.data),
    acceptance: acceptance.input,
    publications: [],
  };
  const publications = new Map();
  for (const [i, { Register, Blobs }] of range.Batches.entries()) {
    const manifest = encodeManifest(Prepared[i].Manifest);
    assert.equal(batchID(manifest), ids[i]);
    assert.equal(Register.topics[1], ids[i]);
    assert.equal(Register.data, manifest);
    checkedEvent(Register, route.address, ids[i], "BatchRegistered");
    const open = (log) =>
      evidenceTransaction(log, json(join(evidence, BigInt(log.blockNumber) + ".block.json")));
    open(Register);
    const ordered = Prepared[i].BlobVersionedHashes;
    const seen = new Set();
    for (const entry of Blobs.sort(compareLogs)) {
      assert(compareLogs(Register, entry) < 0 && compareLogs(entry, range.Accept) < 0);
      if (!seen.size) assert.equal(entry.transactionHash, Register.transactionHash);
      assert(!publications.has(entry.transactionHash));
      const { tx: transaction, receipt: paid } = open(entry);
      const { groupIndex } = checkedEvent(
        entry,
        route.address,
        ids[i],
        "DAPublished",
        ordered.length,
      );
      const { offset, count } = groupBounds(ordered.length, groupIndex);
      const { functionName, args } = decodeFunctionData({ abi, data: transaction.input });

      if (functionName === "publishDACompact") {
        assert.notEqual(entry.transactionHash, Register.transactionHash);
        assert.equal(args[0], metadataCommitment(manifest));
        assert.equal(args[1] >> 32n, BigInt(ordered.length));
        assert.equal(groupIndex, Number(args[1] & 0xffffffffn));
      } else {
        assert.equal(sliceHex(transaction.input, 0, 4), publishDA);
        assert.equal(sliceHex(transaction.input, 4, 260), manifest);
        assert.equal(groupIndex, args[1]);
      }
      const hashes = transaction.blobVersionedHashes;
      assert.deepEqual(args[2], blobGroupProof(ordered, groupIndex));
      assert.equal(transaction.input, encodeFunctionData({ abi, functionName, args }));
      assert.deepEqual(hashes, ordered.slice(offset, offset + count));
      assert.equal(BigInt(paid.blobGasUsed), 131072n * BigInt(hashes.length));
      const events = paid.logs
        .filter((l) => l.address.toLowerCase() === route.address.toLowerCase())
        .map((l) => decodeEventLog({ abi, ...l }));
      const slices = events.filter((e) => e.eventName === "DAPublished");
      assert.equal(slices.length, 1);
      assert.deepEqual(slices[0].args, { batchID: ids[i], groupIndex });
      assert.equal(
        events.filter((e) => e.eventName === "BatchRegistered").length,
        Number(transaction.hash === Register.transactionHash),
      );
      assert(!seen.has(groupIndex));
      seen.add(groupIndex);
      calls.publications.push({ hash: transaction.hash, input: transaction.input });
      publications.set(transaction.hash, {
        hash: transaction.hash,
        calldataBytes: (transaction.input.length - 2) / 2,
        gas: BigInt(paid.gasUsed),
        blobGas: BigInt(paid.blobGasUsed ?? 0),
        feeWei:
          BigInt(paid.gasUsed) * BigInt(paid.effectiveGasPrice) +
          BigInt(paid.blobGasUsed ?? 0) * BigInt(paid.blobGasPrice ?? 0),
      });
    }
    assert.deepEqual(
      seen,
      new Set(Array.from({ length: groupCount(ordered.length) }, (_, j) => j)),
    );
  }
  const prices = Array.from(publications.values());
  const acceptanceFeeWei = BigInt(receipt.gasUsed) * BigInt(receipt.effectiveGasPrice);
  const cost = {
    acceptedID: accepted.acceptedID,
    acceptanceGas: BigInt(receipt.gasUsed),
    acceptanceCalldataBytes: (acceptance.input.length - 2) / 2,
    acceptanceFeeWei,
    publications: prices,
    publicationGas: prices.reduce((sum, p) => sum + p.gas, 0n),
    blobGas: prices.reduce((sum, p) => sum + p.blobGas, 0n),
    publicationCalldataBytes: prices.reduce((sum, p) => sum + p.calldataBytes, 0),
    publicationAndAcceptanceFeeWei: prices.reduce((sum, p) => sum + p.feeWei, acceptanceFeeWei),
  };
  writeFileSync(join(work, name + ".receipt.json"), JSON.stringify(receipt) + "\n");
  writeFileSync(join(work, name + ".cost.json"), stringifyProtocolJSON(cost) + "\n");
  writeFileSync(join(work, name + ".calldata.json"), JSON.stringify(calls) + "\n");
  files.push(
    name + ".accepted.json",
    name + ".receipt.json",
    name + ".cost.json",
    name + ".calldata.json",
  );
}
for (const file of ["manifest", "authority", "commitments", "evidence"])
  files.push("source/" + file + ".json");
writeFileSync(join(work, "history-route.json"), stringifyProtocolJSON(route) + "\n");
await create(
  {
    cwd: work,
    file: join(work, mode + "-history.tar.gz"),
    strict: true,
    portable: true,
    noMtime: true,
    gzip: true,
  },
  files.sort(),
);
