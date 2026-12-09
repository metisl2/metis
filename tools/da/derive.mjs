// Rebuild the complete fixture replay prefix against an independently validated
// Fulu CL/EL pair. The only shared inputs with a publisher are the deployment
// configuration and the approved Metis Genesis.
import { parseProtocolJSON } from "./protocol-json.mjs";
import { blobHashCommitment, publicationCarrier, publicationCover } from "./publication-cover.mjs";
import { checkpointRecoveryCommand } from "../go-command.mjs";
import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import {
  existsSync,
  mkdtempSync,
  mkdirSync,
  readFileSync,
  readdirSync,
  renameSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  createPublicClient,
  http,
  decodeAbiParameters,
  decodeFunctionResult,
  encodeFunctionData,
  encodeAbiParameters,
  keccak256,
  parseAbiParameters,
  stringToHex,
} from "viem";

import { parseArgs } from "node:util";
const {
  positionals: [routeFile, genesisDir, datadir, history],
  values: options,
} = parseArgs({
  allowPositionals: true,
  options: {
    at: { type: "string" },
    anchor: { type: "boolean" },
    evidence: { type: "string" },
    records: { type: "string" },
    "prepared-index": { type: "string", multiple: true },
  },
});
if (!datadir && !options.anchor)
  throw Error("usage: derive.mjs ROUTE GENESIS_SOURCE DATADIR [VERIFIABLE_HISTORY]");

let replayBinary = process.env.METIS_REPLAY_BIN;
function runReplay(args, options) {
  // Execute the binary directly to preserve its validation exit statuses.
  if (!replayBinary) {
    const dir = mkdtempSync(join(tmpdir(), "metis-replay-"));
    process.once("exit", () => rmSync(dir, { recursive: true, force: true }));
    replayBinary = join(dir, "metis-replay");
    execFileSync("go", ["build", "-o", replayBinary, "./cmd/metis-replay"]);
  }
  return spawnSync(replayBinary, args, options);
}

// EX_TEMPFAIL is consumed by the Go collector only for transport outages.
if (options.anchor)
  process.on("uncaughtException", (error) => {
    let temporary = false;
    for (let cause = error; cause; cause = cause.cause) {
      if (
        [429, 502, 503, 504].includes(cause.status) ||
        [
          "ECONNREFUSED",
          "ECONNRESET",
          "ETIMEDOUT",
          "EAI_AGAIN",
          "UND_ERR_SOCKET",
          "UND_ERR_CONNECT_TIMEOUT",
        ].includes(cause.code) ||
        cause.name === "TimeoutError"
      )
        temporary = true;
    }
    console.error(error);
    process.exitCode = temporary ? 75 : 1;
  });
const {
  execution,
  beacon,
  address,
  genesisHash,
  fromBlock,
  settlementProfile,
  instance: approvedInstance,
  network,
  outboxDomain,
  successorOutboxDomain,
  outboxActivationE,
  archives = [],
  proxyCodeHash,
  implementation,
  implementationCodeHash,
} = parseProtocolJSON(readFileSync(routeFile));
const authority = parseProtocolJSON(readFileSync(join(genesisDir, "authority.json")));
assert.equal(genesisHash, authority.genesis);
const client = createPublicClient({ transport: http(execution) });
assert.equal((await client.getBlock({ blockNumber: 0n })).hash, genesisHash);
const chainId = await client.getChainId();
assert.equal(BigInt(chainId), BigInt(authority.chain.chainId));
const abi = JSON.parse(readFileSync("contracts/out/L1Settlement.sol/L1Settlement.json")).abi;
const event = (name) => abi.find((e) => e.type === "event" && e.name === name);
const tuple = parseAbiParameters(
  "(bytes32 networkInstanceId, uint32 daCodecVersion, bytes32 authListCommitment, uint64 startHeight, uint64 endHeight, bytes32 parentBlockId, bytes32 lastBlockId, bytes32 replayCommitment, uint64 encodedLength, bytes32 blobHashesCommitment)",
);
const domain = (s) => keccak256(stringToHex(s));
const blobPayloadBytes = 4096 * 31;
const stringify = (value) =>
  JSON.stringify(value, (_, v) => (typeof v === "bigint" ? JSON.rawJSON(v.toString()) : v));
const approvedGenesis = JSON.parse(readFileSync(join(genesisDir, "commitments.json")));
async function cl(path) {
  const res = await fetch(new URL(path, beacon), {
    headers: { accept: "application/json" },
    signal: AbortSignal.timeout(30000),
  });
  if (!res.ok)
    throw Object.assign(Error("Beacon HTTP " + res.status + " for " + path), {
      status: res.status,
    });
  return res.json();
}
const genesis = (await cl("/eth/v1/beacon/genesis")).data;
assert.equal(genesis.genesis_validators_root, authority.beaconGenesis.genesis_validators_root);
async function executionView(signed) {
  assert.equal(signed.execution_optimistic, false);
  const body = signed.data.message.body;
  if (signed.version.toLowerCase() === "gloas") {
    const bid = body.signed_execution_payload_bid.message;
    const parent = await client.getBlock({ blockHash: bid.parent_block_hash });
    assert.equal((await client.getBlock({ blockNumber: parent.number })).hash, parent.hash);
    return parent;
  }
  assert.equal(signed.version.toLowerCase(), "fulu");
  const payload = body.execution_payload;
  const block = await client.getBlock({ blockNumber: BigInt(payload.block_number) });
  assert.equal(block.hash, payload.block_hash);
  return block;
}

async function safeView() {
  const checkpoints = await cl("/eth/v1/beacon/states/head/finality_checkpoints");
  assert.equal(checkpoints.execution_optimistic, false);
  const justified = await cl("/eth/v2/beacon/blocks/" + checkpoints.data.current_justified.root);
  assert.equal(justified.execution_optimistic, false);
  const commonBlock = await executionView(justified);
  const head = await client.getBlock({ blockTag: "safe" });
  // During an epoch transition the EL and CL can report different progress.
  // Use only the common prefix of the two locally authenticated histories.

  return head.number < commonBlock.number ? head : commonBlock;
}
async function verifyInstance(read) {
  const instance = await read("settlementInstance");
  assert.equal(instance, approvedInstance);
  assert.equal(await read("network"), network);
  assert.deepEqual(await read("genesisAnchor"), [
    approvedGenesis.GenesisBlockID,
    approvedGenesis.ConsensusStateRoot,
    approvedGenesis.ExecutionBlockHash,
    approvedGenesis.ExecutionStateRoot,
  ]);

  const profile = await read("settlementProfile");
  assert.equal(profile, settlementProfile, "unexpected settlement profile");
  return { instance, profile };
}
async function derive(view) {
  if (options.at) {
    const point = await client.getBlock({ blockHash: options.at });
    assert(point.number <= view.number);
    assert.equal((await client.getBlock({ blockNumber: point.number })).hash, options.at);
    view = point;
  }
  async function read(functionName, args = []) {
    const result = await client.request({
      method: "eth_call",
      params: [
        { to: address, data: encodeFunctionData({ abi, functionName, args }) },
        { blockHash: view.hash, requireCanonical: true },
      ],
    });
    return decodeFunctionResult({ abi, functionName, data: result });
  }
  if (!options.anchor && view.number < BigInt(fromBlock)) {
    return stringify({
      safeView: view.hash,
      verifiedReplay: null,
      heights: [],
      unavailable: [],
      next: { height: 1 },
    });
  }
  const { instance, profile } = await verifyInstance(read);
  if (options.anchor) {
    const block = { blockHash: view.hash, requireCanonical: true };
    const slot = "0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc";
    const proxyCode = await client.request({ method: "eth_getCode", params: [address, block] });
    assert.equal(keccak256(proxyCode), proxyCodeHash, "unexpected settlement proxy runtime");
    const impl = await client.request({
      method: "eth_getStorageAt",
      params: [address, slot, block],
    });
    assert.equal("0x" + impl.slice(-40), implementation.toLowerCase());
    const code = await client.request({ method: "eth_getCode", params: [implementation, block] });
    assert.equal(
      keccak256(code),
      implementationCodeHash,
      "unexpected settlement implementation runtime",
    );
    const accepted = await read("currentAnchor");
    if (accepted.outbox.present) {
      assert(
        outboxDomain &&
          BigInt(outboxDomain) !== 0n &&
          accepted.outbox.identity ===
            (outboxActivationE && accepted.executionHeight >= BigInt(outboxActivationE)
              ? successorOutboxDomain
              : outboxDomain),
      );
    } else {
      assert.deepEqual(accepted.outbox, {
        present: false,
        identity: "0x" + "00".repeat(32),
        root: "0x" + "00".repeat(32),
        count: 0n,
      });
    }
    console.log(
      JSON.stringify({
        accepted: {
          H: accepted.consensusHeight.toString(),
          E: accepted.executionHeight.toString(),
          BlockID: accepted.consensusBlockID,
          ConsensusRoot: accepted.consensusStateRoot,
          ExecutionHash: accepted.executionBlockHash,
          ExecutionRoot: accepted.executionStateRoot,
        },
        profile,
        network: await read("network"),
        instance,
        chainId: String(chainId),
        genesisHash,
        address,
        execution,
        implementation,
        proxyCodeHash,
        implementationCodeHash,
      }),
    );
    process.exit(0);
  }
  const query = { address, fromBlock: BigInt(fromBlock), toBlock: view.number, strict: true };
  const workIndices = new Map();
  for (const file of options["prepared-index"] ?? []) {
    for (const line of readFileSync(file, "utf8").split("\n").filter(Boolean)) {
      const row = parseProtocolJSON(line);
      workIndices.set(row.ID, row.BlobVersionedHashes);
    }
  }
  const acceptedLogs = await client.getLogs({ ...query, event: event("RangeAccepted") });
  const accepted = new Map(acceptedLogs.map((log) => [log.args.batch, log]));
  const registered = await client.getLogs({ ...query, event: event("BatchRegistered") });
  const published = await client.getLogs({ ...query, event: event("DAPublished") });
  const batches = new Map();
  for (const log of registered) {
    const [m] = decodeAbiParameters(tuple, log.args.manifest);
    const id = keccak256(
      encodeAbiParameters(
        [...parseAbiParameters("bytes32"), ...tuple],
        [domain("METIS_BATCH_V1"), m],
      ),
    );
    assert.equal(id, log.args.batchID);
    const count = Math.ceil(Number(m.encodedLength) / blobPayloadBytes);
    assert.equal(await read("batchBlobCount", [id]), count);
    batches.set(id, { id, m, count, publications: [] });
  }

  async function blockData(log) {
    const block = await client.getBlock({
      blockNumber: log.blockNumber,
      includeTransactions: true,
    });
    assert.equal(block.hash, log.blockHash);
    const slot = (block.timestamp - BigInt(genesis.genesis_time)) / BigInt(authority.slotSeconds);
    const header = await cl("/eth/v1/beacon/headers/" + slot);
    assert.equal(header.execution_optimistic, false);
    assert.equal(header.data.canonical, true);
    const root = header.data.root;
    const signed = await cl("/eth/v2/beacon/blocks/" + root);
    assert.equal(signed.execution_optimistic, false);
    const body = signed.data.message.body;
    const carrier =
      signed.version.toLowerCase() === "gloas"
        ? body.signed_execution_payload_bid.message
        : body.execution_payload;
    assert.equal(carrier.block_hash, block.hash);
    const blobs = (await cl("/eth/v1/beacon/blobs/" + root)).data;
    let offset = 0;
    const offsets = new Map();
    for (const tx of block.transactions) {
      offsets.set(tx.hash, offset);
      offset += tx.blobVersionedHashes?.length ?? 0;
    }
    assert.equal(blobs.length, offset);
    return { block, blobs, offsets };
  }
  async function verifyReceipt(log) {
    const receipt = await client.getTransactionReceipt({ hash: log.transactionHash });
    assert.equal(receipt.status, "success");
    assert.equal(receipt.blockHash, log.blockHash);
    assert(
      receipt.logs.some(
        (l) =>
          l.logIndex === log.logIndex &&
          l.address.toLowerCase() === address.toLowerCase() &&
          l.data === log.data &&
          l.topics.join() === log.topics.join(),
      ),
    );
  }
  for (const log of published) {
    const { batchID, publicationID, blobOffset } = log.args;
    const batch = batches.get(batchID);
    if (!batch || blobOffset >= batch.count) continue;
    assert.equal(await read("publications", [publicationID]), true);
    await verifyReceipt(log);
    const tx = await client.getTransaction({ hash: log.transactionHash });
    batch.publications.push(publicationCarrier(instance, log, tx));
  }

  let height = 0n,
    head = null;
  const heights = new Map();
  const unavailable = [];
  const blockers = [];
  const candidates = [...batches.values()].sort((a, b) =>
    a.m.startHeight < b.m.startHeight ? -1 : a.m.startHeight > b.m.startHeight ? 1 : 0,
  );
  for (const { id, m, count, publications } of candidates) {
    if (m.startHeight > height + 1n) continue;
    const batch = { batchID: id, startHeight: m.startHeight, endHeight: m.endHeight };
    const acceptance = accepted.get(id);
    let hashes;
    let sources = publications;
    if (acceptance) {
      await verifyReceipt(acceptance);
      const earlier = publications.filter(
        (p) =>
          p.blockNumber < acceptance.blockNumber ||
          (p.blockNumber === acceptance.blockNumber && p.logIndex < acceptance.logIndex),
      );
      const byID = new Map(earlier.map((p) => [p.args.publicationID, p]));
      hashes = [];
      for (const publication of acceptance.args.publicationIDs) {
        const found = byID.get(publication);
        assert.ok(found, "missing accepted publication");
        assert.equal(found.args.blobOffset, hashes.length, "accepted publication offset");
        hashes.push(...found.args.versionedHashes);
      }
      sources = earlier;
    } else {
      hashes = workIndices.get(id);
      if (!hashes) {
        blockers.push({ ...batch, reason: "blobIndexUnavailable" });
        continue;
      }
    }
    if (
      !Array.isArray(hashes) ||
      hashes.length !== count ||
      blobHashCommitment(hashes) !== m.blobHashesCommitment
    ) {
      blockers.push({ ...batch, reason: "validationFailed" });
      continue;
    }
    const positions = new Map();
    for (const log of sources) {
      const { blobOffset, versionedHashes } = log.args;
      if (!versionedHashes.every((hash, i) => hash === hashes[blobOffset + i])) continue;
      for (let i = 0; i < versionedHashes.length; i++) {
        const index = blobOffset + i;
        const refs = positions.get(index) ?? [];
        refs.push({ log, index: i });
        positions.set(index, refs);
      }
    }
    if (!publicationCover(hashes, sources)) {
      const missing = hashes.findIndex((_, i) => !positions.has(i));
      blockers.push({
        ...batch,
        reason: "publicationIncomplete",
        blobIndex: missing >= 0 ? missing : undefined,
      });
      continue;
    }
    const dir = mkdtempSync(join(tmpdir(), "metis-da-"));
    try {
      writeFileSync(join(dir, "manifest.json"), stringify(m));
      writeFileSync(join(dir, "blob-hashes.json"), stringify(hashes));
      const loaded = new Map();
      const invalid = new Set();
      // Keep the remaining sources for each position until RecoverBatch has
      // authenticated every Blob. A successful HTTP read only supplies bytes.
      async function* sources(i, refs) {
        for (const { log, index } of refs) {
          try {
            if (!loaded.has(log.blockHash)) loaded.set(log.blockHash, await blockData(log));
            const { blobs, offsets } = loaded.get(log.blockHash);
            const blob = blobs[offsets.get(log.transactionHash) + index];
            if (blob) yield Buffer.from(blob.slice(2), "hex");
          } catch (error) {
            console.error(error.message);
          }
        }
        if (archives.length) {
          const urls = archives.map(
            (base) =>
              new URL("batches/" + id + "/blobs/" + i, base.endsWith("/") ? base : base + "/").href,
          );
          const mirror = runReplay(["fetch-blob", hashes[i], ...urls]);
          if (mirror.error) throw mirror.error;
          if (mirror.status === 0) yield mirror.stdout;
          else {
            if (mirror.status === 2) invalid.add(i);
            console.error(mirror.stderr.toString());
          }
        }
      }
      const readers = new Map();
      async function retrieve(i) {
        const { value, done } = await readers.get(i).next();
        if (!done) writeFileSync(join(dir, i + ".blob"), value);
        else
          blockers.push({
            ...batch,
            reason: invalid.has(i) ? "validationFailed" : "dataUnavailable",
            blobIndex: i,
          });
        return !done;
      }
      let complete = true;
      for (const i of hashes.keys()) {
        readers.set(i, sources(i, positions.get(i)));
        if (!(await retrieve(i))) {
          complete = false;
          break;
        }
      }
      const args = ["import", dir, "--datadir", datadir, "--network", genesisDir];
      if (history) args.push("--history", history);
      if (options.records) args.push("--records", options.records);
      let result;
      while (complete) {
        const imported = runReplay(args, { encoding: "utf8", maxBuffer: 32 << 20 });
        if (imported.error) throw imported.error;
        if (imported.status === 0) {
          result = imported.stdout;
          break;
        }
        if (imported.status === 3) {
          const i = Number(imported.stdout.trim());
          invalid.add(i);
          complete = await retrieve(i);
        } else if (imported.status === 2) {
          const reason = imported.stderr.includes("SIGNATURE_AUTH_PENDING")
            ? "signatureAuthPending"
            : "validationFailed";
          blockers.push({ ...batch, reason });
          console.error(imported.stderr);
          break;
        } else {
          throw new Error(imported.stderr || "replay process failed");
        }
      }
      if (result === undefined) {
        unavailable.push(id);
        continue;
      }
      const rows = result
        .trim()
        .split("\n")
        .map((v) => JSON.parse(v, (_, x, c) => (typeof x === "number" ? BigInt(c.source) : x)));
      for (const row of rows) heights.set(row.H, row);
      if (m.endHeight > height) {
        height = m.endHeight;
        head = rows.at(-1);
      }
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  }
  // Recheck canonicality and the Safe view after all reads and STF installation.
  const latest = await safeView();
  assert(latest.number >= view.number);
  assert.equal((await client.getBlock({ blockNumber: view.number })).hash, view.hash);

  return stringify({
    safeView: view.hash,
    verifiedReplay: head,
    heights: [...heights.values()],
    next: {
      height: height + 1n,
      ...blockers.find((b) => b.startHeight <= height + 1n && b.endHeight > height),
    },
    unavailable,
  });
}
async function publishHeads(view, derived) {
  const canonical = await executionView(await cl("/eth/v2/beacon/blocks/head"));
  const atHead = (functionName, args = []) =>
    client.readContract({ abi, address, functionName, args, blockNumber: canonical.number });
  if (view.number < BigInt(fromBlock)) await verifyInstance(atHead);
  const observedHeight = await atHead("latestAcceptedHeight");
  let accepted = null,
    acceptedID = "0x" + "00".repeat(32);
  if (observedHeight > 0n) {
    const [record, id] = await atHead("readAcceptedRecord", [observedHeight]);
    const h = record.postAnchor;
    accepted = {
      H: h.consensusHeight,
      E: h.executionHeight,
      BlockID: h.consensusBlockID,
      ConsensusRoot: h.consensusStateRoot,
      ExecutionHash: h.executionBlockHash,
      ExecutionRoot: h.executionStateRoot,
    };
    acceptedID = id;
  }
  let finalized = null,
    finalizedID = "0x" + "00".repeat(32);
  mkdirSync(datadir, { recursive: true });
  const index = join(datadir, "settlement-heads.json");
  const previous = existsSync(index)
    ? JSON.parse(readFileSync(index), (_, v, c) => (typeof v === "number" ? BigInt(c.source) : v))
    : null;
  if (previous) {
    assert.equal(previous.Instance, approvedInstance);
    assert.equal(previous.Network, network);
    assert.equal(previous.Genesis, approvedGenesis.GenesisBlockID);
  }
  const finalizedRecords = previous?.FinalizedRecords ?? [];
  const known = new Map(finalizedRecords.map((r) => [r.ID, r]));
  if (options.evidence && existsSync(options.evidence)) {
    const dir = options.evidence;
    const regAbi = JSON.parse(
      readFileSync("contracts/out/HistoryRegistry.sol/HistoryRegistry.json"),
    ).abi;
    const registry = await atHead("historyRegistry");
    for (const file of readdirSync(dir).filter((n) => n.endsWith(".result.json"))) {
      try {
        const { acceptedID: id, checkpoint } = JSON.parse(readFileSync(join(dir, file)));
        if (known.get(id)?.RegisteredID) continue;
        assert.equal(
          await client.readContract({
            abi: regAbi,
            address: registry,
            functionName: "registered",
            args: [checkpoint],
            blockNumber: canonical.number,
          }),
          true,
        );
        const verify = spawnSync(
          ...checkpointRecoveryCommand([
            "verify-accepted",
            "--registration",
            join(dir, checkpoint + ".registration.json"),
            "--id",
            checkpoint,
            "--preset",
            authority.preset ?? "mainnet",
            "--gloas-epoch",
            authority.gloasEpoch,
            routeFile,
            id,
            join(dir, id + "." + checkpoint + ".evidence.json"),
          ]),
          { encoding: "utf8" },
        );
        if (verify.status !== 0) throw Error(verify.stderr);
        const h = JSON.parse(verify.stdout, (_, v, c) =>
          typeof v === "number" ? BigInt(c.source) : v,
        );
        const { Outbox, ...head } = h;
        const record = { ID: id, RegisteredID: checkpoint, Head: head, Outbox };
        const previous = known.get(id);
        if (previous) Object.assign(previous, record);
        else finalizedRecords.push(record);
        known.set(id, record);
      } catch (err) {
        console.error("Accepted finality evidence unavailable:", file, err.message);
      }
    }
  }
  for (const r of finalizedRecords) {
    if (!finalized || r.Head.H > finalized.H) {
      finalized = r.Head;
      finalizedID = r.ID;
    }
  }
  assert.equal((await client.getBlock({ blockNumber: canonical.number })).hash, canonical.hash);
  const output = {
    Network: network,
    Instance: approvedInstance,
    Genesis: approvedGenesis.GenesisBlockID,
    CanonicalView: canonical.hash,
    SafeView: view.hash,
    VerifiedReplay: derived.verifiedReplay,
    replayProgress: {
      safeView: derived.safeView,
      height: derived.verifiedReplay?.H ?? 0,
      next: derived.next,
    },
    DAPrefix: derived.heights,
    FinalizedRecords: finalizedRecords,
    Accepted: accepted,
    AcceptedID: acceptedID,
    Finalized: finalized,
    FinalizedID: finalizedID,
  };
  const temp = index + "." + process.pid;
  writeFileSync(temp, stringify(output));
  renameSync(temp, index);
}
const view = options.anchor
  ? await executionView(await cl("/eth/v2/beacon/blocks/head"))
  : await safeView();
const result = await derive(view);
console.log(result);
if (!options.at) {
  const data = JSON.parse(result, (_, v, c) => (typeof v === "number" ? BigInt(c.source) : v));
  await publishHeads(view, data);
}
