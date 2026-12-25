import assert from "node:assert/strict";
import { createMPT, createMerkleProof } from "@ethereumjs/mpt";
import { once } from "node:events";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import test from "node:test";
import {
  concatHex,
  createPublicClient,
  custom,
  decodeFunctionData,
  stringToHex,
  encodeAbiParameters,
  getFunctionSelector,
  hexToBytes,
  keccak256,
  parseAbiParameters,
  RpcRequestError,
  toHex,
  toRlp,
  zeroAddress,
  zeroHash,
  type Hash,
  type Hex,
} from "viem";
import { batchCommitment } from "./settlement.ts";
import { outboxRootSlot } from "./outbox-opening.ts";
import { bridgeTreeSlot, bridgeMessageID } from "./bridge.ts";
import { tilePath } from "./imt.ts";
import { StaticReader } from "./static-reader.ts";
import {
  bridgeTreeID,
  discoverStaticBatch,
  discoverStaticExecution,
  staticExecution,
  verifyPublishedRange,
  decodeAcceptedOpening,
  staticRootObjects,
  readRootRef,
  encodeAcceptedOpening,
  contracts,
} from "./static-execution.ts";

test("exact and historical root proofs have flat ABI preimages", () => {
  const vectors = JSON.parse(
    readFileSync(new URL("../spec/testvectors/executor/root-proof.json", import.meta.url), "utf8"),
  );
  for (const v of vectors) {
    const raw = encodeAcceptedOpening({ ...v, height: BigInt(v.height) });
    assert.equal(raw, v.encoded);
    assert.equal(keccak256(raw), v.digest);
  }
  assert.equal(hexToBytes(vectors[0].encoded).length, 64);
});

test("staged RootRef matches the shared byte vector", () => {
  const read = (name: string) =>
    JSON.parse(readFileSync(new URL(`../spec/testvectors/${name}.json`, import.meta.url), "utf8"));
  const { identity } = read("bridge/root");
  const v: {
    accepted: {
      H: number;
      E: number;
      BlockID: Hash;
      ConsensusRoot: Hash;
      ExecutionHash: Hash;
      ExecutionRoot: Hash;
      BatchCommitment: Hash;
      ProofConfigHash: Hash;
      Outbox: { present: boolean; identity: Hash; root: Hash; count: number };
    };
    acceptedID: Hash;
    account: Hex[];
    count: Hex[];
    root: Hex[];
    manifest: ReturnType<typeof staticRootObjects>["manifest"];
    objects: Record<string, Hex>;
  } = read("executor/staged-root");
  const a = v.accepted;
  const post = {
    consensusHeight: BigInt(a.H),
    consensusBlockID: a.BlockID,
    consensusStateRoot: a.ConsensusRoot,
    executionHeight: BigInt(a.E),
    executionBlockHash: a.ExecutionHash,
    executionStateRoot: a.ExecutionRoot,
    outbox: { ...a.Outbox, count: BigInt(a.Outbox.count) },
  };
  const result = staticRootObjects(
    {
      ...identity,
      epochCapacity: BigInt(identity.epochCapacity),
      epoch: BigInt(identity.epoch),
      epochStartNonce: BigInt(identity.epochStartNonce),
      epochCount: BigInt(identity.epochCount),
      rootGlobalCount: BigInt(identity.rootGlobalCount),
    },
    {
      height: BigInt(a.H),
      acceptedID: v.acceptedID,
      outboxAccount: v.account,
      tree: { count: v.count, root: v.root },
    },
    [a.BatchCommitment, a.ProofConfigHash, post],
  );
  assert.deepEqual(result, { manifest: v.manifest, objects: v.objects });
});

test("static wallet discovery and execution", async (t) => {
  const v: {
    tree: Hash;
    first: Hash;
    next: Hash;
    nextRoot: Hash;
    objects: Record<string, Hash>;
    batch: { acceptedID: Hash; first: Hex; cached: Hex };
  } = JSON.parse(
    readFileSync(
      new URL("../spec/testvectors/executor/static-discovery.json", import.meta.url),
      "utf8",
    ),
  );
  const objects = new Map<string, Uint8Array>(
    Object.entries(v.objects).map(([p, raw]) => [p, hexToBytes(raw)]),
  );
  const dir = "v1/trees/" + v.tree + "/epochs/0";
  const json = (obj: unknown) => new TextEncoder().encode(JSON.stringify(obj));
  const catalog = (path: string, rootRef: Hash) => {
    const bytes = json({ rootRef });
    const page = keccak256(bytes);
    objects.set(path + "/index.json", json({ page }));
    objects.set(path + "/pages/" + page + ".json", bytes);
  };
  objects.set(dir + "/latest.json", json({ rootRef: v.next, rootIdentity: v.nextRoot }));
  objects.delete("v1/rootrefs/" + v.next + ".bin");
  catalog("v1/root-evidence/" + v.nextRoot, v.first);
  let envelopeReads = 0;
  let corruptNextEnvelope = false;
  const server = createServer((req, res) => {
    if (req.url === "/" + dir + "/messages/0") {
      envelopeReads++;
      if (corruptNextEnvelope) {
        corruptNextEnvelope = false;
        res.end("partial");
        return;
      }
    }
    const body = objects.get(req.url!.slice(1));
    if (!body) res.writeHead(404);
    res.end(body);
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => new Promise<void>((resolve) => server.close(() => resolve())));
  const addr = server.address();
  assert(addr && typeof addr === "object");
  const origin = new URL("http://127.0.0.1:" + addr.port);
  const config = {
    chainId: 1,
    genesisHash: v.tree,
    dispatcher: toHex(10, { size: 20 }),
    receiver: { Account: toHex(10, { size: 20 }), CodeHash: keccak256("0x01") },
    settlementDeployment: { Account: toHex(20, { size: 20 }), CodeHash: keccak256("0x01") },
    registry: zeroAddress,
    settlement: toHex(20, { size: 20 }),
    network: zeroHash,
    instance: zeroHash,
  };
  let cold = false;

  const settlementReplies = new Map<bigint, Hash>();
  let settlementReads = 0;
  const outbox = toHex(30, { size: 20 });
  const outboxCode = keccak256("0x03");
  let outboxReads = 0;
  const counters = () => ({ chain: 0, genesis: 0, head: 0, code: 0, getter: 0, roots: 0 });
  let reads = counters();
  const twoCandidates = { chain: 1, genesis: 1, head: 1, code: 2, getter: 4, roots: 2 };
  let rejectNextCode = false;
  let onCacheRead: (() => void) | undefined;
  let simulate: ((data: Hex) => void) | undefined;
  const client = createPublicClient({
    transport: custom({
      request: async ({ method, params }) => {
        if (method === "eth_chainId") {
          reads.chain++;
          return toHex(1);
        }
        if (method === "eth_getBlockByNumber") {
          if (params[0] === "latest") reads.head++;
          else reads.genesis++;
          return { hash: v.tree, number: "0x1" };
        }
        assert.deepEqual(params[1], {
          blockHash: v.tree,
          requireCanonical: true,
        });
        if (method === "eth_getCode") {
          reads.code++;
          if (rejectNextCode && params[0] === config.settlementDeployment.Account) {
            rejectNextCode = false;
            return "0x02";
          }
          return "0x01";
        }
        assert.equal(method, "eth_call");
        if (
          ["settlement()", "historyRegistry()", "network()", "settlementInstance()"].some((fn) =>
            params[0].data.startsWith(getFunctionSelector(fn)),
          )
        ) {
          reads.getter++;
          return params[0].data === getFunctionSelector("settlement()")
            ? toHex(20, { size: 32 })
            : zeroHash;
        }
        if (params[0].data.startsWith(getFunctionSelector("authenticatedRoots(uint64,bytes32)"))) {
          reads.roots++;
          onCacheRead?.();
          return cold ? zeroHash : v.tree;
        }
        if (params[0].data === getFunctionSelector("outbox()")) {
          outboxReads++;
          return toHex(BigInt(outbox), { size: 32 });
        }
        if (params[0].data === getFunctionSelector("outboxCodeHash()")) {
          outboxReads++;
          return outboxCode;
        }
        if (params[0].data.startsWith(getFunctionSelector("readAcceptedRecord(uint64)"))) {
          settlementReads++;
          return settlementReplies.get(BigInt("0x" + params[0].data.slice(10)));
        }
        simulate?.(params[0].data);
        return "0x";
      },
    }),
  });
  const rawNext = v.objects["v1/rootrefs/" + v.next + ".bin"];
  assert.throws(() => readRootRef(rawNext, v.first), /RootRef identity mismatch/);
  const { identity: nextIdentity } = readRootRef(rawNext, v.next);
  const { sourceDomain } = nextIdentity;
  const wanted = { tree: v.tree, epoch: 0n, nonce: 0n };
  await t.test("tile format changes only the offline reference", async () => {
    const tiles = JSON.parse(
      readFileSync(new URL("../spec/testvectors/imt/tiles.json", import.meta.url), "utf8"),
    );
    const space = { tree: v.tree, tileFormatVersion: 1, epoch: 0n };
    assert.equal(tilePath(space, 0, 0n, 256), tiles.full);
    assert.equal(tilePath(space, 0, 0n, 2), tiles.partial);
    assert.throws(() => tilePath({ ...space, tileFormatVersion: 2 }, 0, 0n, 2), RangeError);
    assert.equal(tiles.valid.id, v.next);
    assert.equal(tiles.valid.raw, v.objects[`v1/rootrefs/${v.next}.bin`]);
    for (const ref of [tiles.unsupported, tiles.badPadding]) {
      assert.notEqual(ref.id, v.next);
      assert.equal(ref.raw.slice(0, 258), tiles.valid.raw.slice(0, 258));
      assert.equal(ref.raw.slice(-64), tiles.evidence.slice(2));
      objects.set("v1/rootrefs/" + ref.id + ".bin", hexToBytes(ref.raw));
      await assert.rejects(
        () => staticExecution(origin, client, config, wanted, ref.id),
        ref === tiles.unsupported
          ? /unsupported tile format version/
          : /32-bit unsigned integer range|noncanonical RootRef/,
      );
    }
  });
  await t.test("rejects unapproved deployments even for a cached root", async () => {
    for (const name of ["receiver", "settlementDeployment"] as const) {
      const approved = config[name];
      for (const deployment of [
        { ...approved, CodeHash: zeroHash },
        { ...approved, Account: toHex(1, { size: 20 }) },
      ]) {
        await assert.rejects(
          () => staticExecution(origin, client, { ...config, [name]: deployment }, wanted, v.first),
          /unapproved proxy/,
        );
      }
    }
    for (const field of ["network", "instance", "registry"] as const) {
      await assert.rejects(
        () =>
          staticExecution(
            origin,
            client,
            { ...config, [field]: toHex(1, { size: field === "registry" ? 20 : 32 }) },
            wanted,
            v.first,
          ),
        /target deployment differs/,
      );
    }
  });
  await t.test("batch simulation preserves effects across dependent ranges", async (t) => {
    const path = "v1/rootrefs/" + v.next + ".bin";
    objects.set(path, hexToBytes(rawNext));
    t.after(() => {
      objects.delete(path);
      simulate = undefined;
    });
    const calls: Hex[] = [];
    simulate = (data) => {
      calls.push(data);
      const call = decodeFunctionData({ abi: contracts, data });
      assert.equal(call.functionName, "executeMessages");
      // The target needs the credit from message 1 to process message 0.
      // Each eth_call starts from the same pinned state.
      let credited = false;
      for (const range of call.args[0]) {
        if (range.startNonce === 1n) credited = true;
        else if (!credited)
          throw new RpcRequestError({
            url: origin.href,
            body: { method: "eth_call", data },
            error: { code: 3, message: "execution reverted: missing credit" },
          });
      }
    };
    const credit = { ...wanted, nonce: 1n };
    const spend = { ...wanted, rootRef: v.next };
    for (const ranges of [
      [credit, spend],
      [{ ...credit, rootRef: v.next }, wanted],
    ]) {
      const batch = await discoverStaticBatch(origin, client, config, ranges);
      assert.equal(batch.transactions[0].data, v.batch.cached);
      assert.deepEqual(calls.splice(0), [v.batch.cached]);
    }
    await assert.rejects(
      () => discoverStaticBatch(origin, client, config, [spend, credit]),
      /missing credit/,
    );
    await assert.rejects(
      () => staticExecution(origin, client, config, wanted, v.next),
      /missing credit/,
    );
  });
  await t.test("catalog placement, cached roots and overlapping ranges", async () => {
    await assert.rejects(() => discoverStaticExecution(origin, client, config, wanted));
    catalog(dir + "/roots", v.first);
    await assert.rejects(
      () =>
        discoverStaticExecution(origin, client, config, wanted, new StaticReader({ requests: 2 })),
      /budget/,
    );
    await assert.rejects(
      () => staticExecution(origin, client, { ...config, genesisHash: zeroHash }, wanted, v.first),
      /target chain/,
    );
    const firstMessage = objects.get(dir + "/messages/0")!;
    for (const offset of [31, 223]) {
      firstMessage[offset] ^= 1;
      await assert.rejects(
        () => staticExecution(origin, client, config, wanted, v.first),
        /does not open/,
      );
      firstMessage[offset] ^= 1;
    }
    const expectedMessageID = bridgeMessageID(sourceDomain, 0n, v.objects[dir + "/messages/0"]);
    await assert.rejects(
      () =>
        staticExecution(
          origin,
          client,
          config,
          { ...wanted, expectedMessageID: zeroHash },
          v.first,
        ),
      /source receipt/,
    );
    const selected = await discoverStaticExecution(origin, client, config, {
      ...wanted,
      expectedMessageID,
    });
    assert.equal(selected.rootRef, v.first);
    assert.equal(selected.transactions.length, 1);
    const protectedPlan = await discoverStaticExecution(origin, client, config, {
      ...wanted,
      expectedMessageID,
      requireAll: true,
    });
    const protectedTx = protectedPlan.transactions[0];
    const strict = decodeFunctionData({ abi: contracts, data: protectedTx.data });
    const ordinary = decodeFunctionData({ abi: contracts, data: selected.transactions[0].data });
    assert.equal(strict.functionName, "executeMessages");
    assert.equal(strict.args[2], true);
    assert.equal(ordinary.args[2], false);
    assert.deepEqual(strict.args[0], ordinary.args[0]);
    objects.set(
      "v1/rootrefs/" + v.next + ".bin",
      hexToBytes(v.objects["v1/rootrefs/" + v.next + ".bin"]),
    );
    const range = await discoverStaticExecution(origin, client, config, { ...wanted, width: 2n });
    assert.equal(range.rootRef, v.next);
    assert.equal(range.transactions.length, 1);
    assert.equal(
      decodeFunctionData({ abi: contracts, data: range.transactions[0].data }).functionName,
      "executeMessages",
    );
    // A caller may change the selected deployment while a plan is in flight.
    const selection = { ...config };
    onCacheRead = () => {
      selection.dispatcher = zeroAddress;
    };
    const batch = await discoverStaticBatch(origin, client, selection, [
      { ...wanted, nonce: 1n },
      wanted,
    ]);
    onCacheRead = undefined;
    assert.equal(batch.transactions[0].to, config.dispatcher);
    assert.deepEqual(batch.rootRefs, [v.next, v.next]);
    assert.equal(batch.transactions.length, 1);
    assert.equal(batch.transactions[0].data, v.batch.cached);
    await assert.rejects(
      () => staticExecution(origin, client, config, { ...wanted, cancel: true }, v.first),
      /one asset/,
    );
    await assert.rejects(
      () =>
        discoverStaticBatch(origin, client, config, [
          { ...wanted, width: 2n },
          { ...wanted, nonce: 1n },
        ]),
      /overlapping source positions/,
    );
  });
  await t.test("257 messages fit one cached Epoch with sufficient reads", async () => {
    const base = nextIdentity;
    const identity = { ...base, epochCapacity: 300n, epochCount: 257n, rootGlobalCount: 257n };
    const tree = bridgeTreeID(identity);
    const leaves: Hash[] = [];
    const source = hexToBytes(v.objects[dir + "/messages/0"]);
    for (let i = 0; i < 257; i++) {
      const raw = source.slice();
      objects.set(`v1/trees/${tree}/epochs/0/messages/${i}`, raw);
      leaves.push(bridgeMessageID(sourceDomain, BigInt(i), toHex(raw)));
    }
    function subtree(index: number, n: number): Hash {
      if (n === 1) return leaves[index];
      const left = 2 ** Math.floor(Math.log2(n - 1));
      return keccak256(concatHex([subtree(index, left), subtree(index + left, n - left)]));
    }
    identity.root = subtree(0, 257);
    const staged = staticRootObjects(
      identity,
      {
        height: 2n,
        acceptedID: v.batch.acceptedID,
        outboxAccount: [],
        tree: { count: [], root: [] },
      },
      [
        zeroHash,
        zeroHash,
        {
          consensusHeight: 2n,
          consensusBlockID: zeroHash,
          consensusStateRoot: zeroHash,
          executionHeight: 2n,
          executionBlockHash: zeroHash,
          executionStateRoot: zeroHash,
          outbox: {
            present: true,
            identity: identity.sourceDomain,
            root: identity.root,
            count: 257n,
          },
        },
      ],
    );
    for (const [key, value] of Object.entries(staged.objects)) objects.set(key, hexToBytes(value));
    const request = { ...wanted, tree, width: 257n, rootRef: staged.manifest.rootRef };
    const read = (requests: number) =>
      discoverStaticBatch(origin, client, config, [request], new StaticReader({ requests }));
    await assert.rejects(() => read(257), /read budget/);
    const result = await read(258);
    assert.equal(result.transactions.length, 1);
    assert.ok(
      result.transactions[0].data.includes(
        toHex(objects.get(`v1/trees/${tree}/epochs/0/messages/256`)!).slice(2),
      ),
    );
    await assert.rejects(
      () => discoverStaticBatch(origin, client, config, Array(33).fill(request)),
      /range count/,
    );
  });
  await t.test(
    "cold wallet checks the installed Accepted and only funds the selected root opening",
    async (t) => {
      // A valid static record can arrive before the target RPC has installed it.
      cold = true;
      const identity = nextIdentity;
      const anchor =
        "(uint64 consensusHeight,bytes32 consensusBlockID,bytes32 consensusStateRoot,uint64 executionHeight,bytes32 executionBlockHash,bytes32 executionStateRoot,(bool present,bytes32 identity,bytes32 root,uint64 count) outbox)";
      function stage(
        height: bigint,
        domain = identity.sourceDomain,
        count = identity.rootGlobalCount,
        historical?: {
          root: typeof identity;
          stateRoot: Hash;
          proof: Pick<Parameters<typeof staticRootObjects>[1], "outboxAccount" | "tree">;
        },
      ) {
        const proof = historical?.proof ?? { outboxAccount: [], tree: { count: [], root: [] } };
        const post = {
          consensusHeight: height,
          consensusBlockID: zeroHash,
          consensusStateRoot: zeroHash,
          executionHeight: height,
          executionBlockHash: zeroHash,
          executionStateRoot: historical?.stateRoot ?? zeroHash,
          outbox: {
            present: true,
            identity: domain,
            count,
            root: historical ? keccak256(stringToHex("next epoch")) : identity.root,
          },
        };
        const batches = batchCommitment([toHex(1n, { size: 32 }), toHex(height, { size: 32 })]);
        const proofConfigHash = toHex(height === 2n ? 7n : 8n, { size: 32 });
        const acceptedID = keccak256(
          encodeAbiParameters(
            parseAbiParameters(`bytes32,bytes32,bytes32,bytes32,bytes32,${anchor}` as const),
            [
              keccak256(stringToHex("METIS_ACCEPTED_V1")),
              config.network,
              config.instance,
              batches,
              proofConfigHash,
              post,
            ],
          ),
        );
        const staged = staticRootObjects(
          historical?.root ?? identity,
          { height, acceptedID, ...proof },
          [batches, proofConfigHash, post],
        );
        for (const [key, value] of Object.entries(staged.objects))
          objects.set(key, hexToBytes(value));
        const recordReply = (id: Hash, approved = proofConfigHash) =>
          encodeAbiParameters(parseAbiParameters(`bytes32,bytes32,${anchor},bytes32` as const), [
            batches,
            approved,
            post,
            id,
          ]);
        return { ref: staged.manifest.rootRef, acceptedID, recordReply };
      }
      const foreign = stage(4n, keccak256(stringToHex("foreign domain")));
      await assert.rejects(
        () => staticExecution(origin, client, config, wanted, foreign.ref),
        /wrong Accepted Outbox domain/,
      );
      const behind = stage(5n, identity.sourceDomain, identity.rootGlobalCount - 1n);
      await assert.rejects(
        () => staticExecution(origin, client, config, wanted, behind.ref),
        /invalid sealed Epoch/,
      );
      const first = stage(2n);
      settlementReplies.set(2n, first.recordReply(zeroHash));
      await assert.rejects(
        () => staticExecution(origin, client, config, wanted, first.ref),
        /differs from target settlement/,
      );
      assert.equal(settlementReads, 1);
      settlementReplies.set(2n, first.recordReply(first.acceptedID, toHex(8, { size: 32 })));
      await assert.rejects(
        () => staticExecution(origin, client, config, wanted, first.ref),
        /differs from target settlement/,
      );
      settlementReplies.set(2n, first.recordReply(first.acceptedID));
      const key =
        "v1/root-evidence/" +
        readRootRef(toHex(objects.get("v1/rootrefs/" + first.ref + ".bin")!)).evidenceID +
        ".bin";
      const original = objects.get(key)!;
      objects.set(key, original.with(63, 8));
      await assert.rejects(
        () => staticExecution(origin, client, config, wanted, first.ref),
        /root evidence identity mismatch/,
      );
      objects.set(key, original);
      const firstUse = await staticExecution(origin, client, config, wanted, first.ref);
      assert.equal(firstUse.length, 1);
      const second = stage(3n);
      settlementReplies.set(3n, second.recordReply(second.acceptedID));
      await t.test(
        "publication requires mirror evidence even for an authenticated root",
        async () => {
          cold = false;
          const verify = () => verifyPublishedRange(origin, client, config, wanted, first.ref);
          try {
            objects.delete(key);
            await staticExecution(origin, client, config, wanted, first.ref);
            await assert.rejects(verify, /unavailable static object v1\/root-evidence/);
            objects.set(key, original.with(63, 8));
            await assert.rejects(verify, /root evidence identity mismatch/);
            objects.set(key, original);
            settlementReplies.set(2n, first.recordReply(zeroHash));
            await assert.rejects(verify, /differs from target settlement/);
            settlementReplies.set(2n, first.recordReply(first.acceptedID));
            const a = await verify();
            const b = await verifyPublishedRange(origin, client, config, wanted, second.ref);
            assert.equal(a.rootID, b.rootID);
            assert.equal(decodeAcceptedOpening(a.proof).acceptedID, first.acceptedID);
            assert.equal(decodeAcceptedOpening(b.proof).acceptedID, second.acceptedID);
            assert.notEqual(first.acceptedID, second.acceptedID);
          } finally {
            objects.set(key, original);
            settlementReplies.set(2n, first.recordReply(first.acceptedID));
            cold = true;
          }
        },
      );
      const livePath = dir + "/live.json",
        permanentPath = dir + "/latest.json";
      objects.set(livePath, json({ rootRef: second.ref, rootIdentity: v.nextRoot }));
      objects.delete(permanentPath);
      assert.equal(
        (await discoverStaticExecution(origin, client, config, wanted)).rootRef,
        second.ref,
      );
      objects.set(permanentPath, json({ rootRef: first.ref, rootIdentity: v.nextRoot }));
      assert.equal(
        (await discoverStaticExecution(origin, client, config, wanted)).rootRef,
        first.ref,
      );
      // A failed deployment check cannot authorize the next candidate, even at the same head.
      rejectNextCode = true;
      reads = counters();
      assert.equal(
        (await discoverStaticExecution(origin, client, config, wanted)).rootRef,
        second.ref,
      );
      assert.equal(reads.code, 4);
      assert.equal(reads.roots, 1);
      settlementReplies.set(2n, first.recordReply(zeroHash));
      assert.equal(
        (await discoverStaticExecution(origin, client, config, wanted)).rootRef,
        second.ref,
      );
      objects.set(livePath, json(null));
      await assert.rejects(() => discoverStaticExecution(origin, client, config, wanted));
      objects.delete(livePath);
      settlementReplies.set(2n, first.recordReply(first.acceptedID));
      reads = counters();
      settlementReads = 0;
      const sharedRoot = await discoverStaticBatch(origin, client, config, [
        wanted,
        { ...wanted, nonce: 1n, rootRef: second.ref },
      ]);
      assert.deepEqual(reads, twoCandidates);
      assert.equal(settlementReads, 2);
      assert.equal(sharedRoot.transactions.length, 1);
      assert.equal(first.acceptedID, v.batch.acceptedID);
      assert.equal(sharedRoot.transactions[0].data, v.batch.first);
      settlementReplies.set(3n, second.recordReply(zeroHash));
      const protectedRequest = {
        ...wanted,
        expectedMessageID: bridgeMessageID(sourceDomain, 0n, v.objects[dir + "/messages/0"]),
        requireAll: true,
      };
      objects.set(dir + "/latest.json", json({ rootRef: second.ref, rootIdentity: v.nextRoot }));
      catalog("v1/root-evidence/" + v.nextRoot, first.ref);
      envelopeReads = 0;
      reads = counters();
      settlementReads = 0;
      const fallback = await discoverStaticExecution(origin, client, config, protectedRequest);
      assert.deepEqual(reads, twoCandidates);
      assert.equal(settlementReads, 2);
      assert.equal(envelopeReads, 1);
      assert.equal(fallback.rootRef, first.ref);
      assert.equal(fallback.transactions.length, 1);
      assert.deepEqual(
        decodeFunctionData({ abi: contracts, data: fallback.transactions[0].data }).args[0],
        decodeFunctionData({ abi: contracts, data: firstUse[0].data }).args[0],
      );
      corruptNextEnvelope = true;
      const retry = await discoverStaticExecution(origin, client, config, protectedRequest);
      assert.equal(retry.rootRef, first.ref);
      assert.equal(envelopeReads, 3);

      await t.test(
        "sealed ranges share only deployment reads and verify each opening",
        async () => {
          // Seal the two-leaf vector under a later checkpoint with three messages.
          const sealed = { ...identity, epochCapacity: 2n };
          const tree = bridgeTreeID(sealed);
          for (const [path, value] of Object.entries(v.objects)) {
            if (path.includes(v.tree)) objects.set(path.replace(v.tree, tree), hexToBytes(value));
          }
          const storage = await createMPT();
          const state = await createMPT();
          const key = (word: Hex) => hexToBytes(keccak256(word));
          const counts = key(bridgeTreeSlot(sealed.sourceDomain));
          const roots = key(outboxRootSlot(sealed.sourceDomain, sealed.epoch));
          await storage.put(counts, toRlp(toHex((3n << 64n) | 2n), "bytes"));
          await storage.put(roots, toRlp(sealed.root, "bytes"));
          await state.put(
            key(outbox),
            toRlp(["0x01", "0x", toHex(storage.root()), outboxCode], "bytes"),
          );
          const proof = {
            outboxAccount: (await createMerkleProof(state, key(outbox))).map((n) => toHex(n)),
            tree: {
              count: (await createMerkleProof(storage, counts)).map((n) => toHex(n)),
              root: (await createMerkleProof(storage, roots)).slice(1).map((n) => toHex(n)),
            },
          };
          const opening = { root: sealed, stateRoot: toHex(state.root()), proof };
          const historical = stage(6n, sealed.sourceDomain, 3n, opening);
          settlementReplies.set(6n, historical.recordReply(historical.acceptedID));
          const span = { ...wanted, tree, rootRef: historical.ref };
          assert.equal(outboxReads, 0);
          await discoverStaticBatch(origin, client, config, [span, { ...span, nonce: 1n }]);
          assert.equal(outboxReads, 2);
          // Sharing deployment metadata cannot authorize a second malformed opening.
          const bad = stage(6n, sealed.sourceDomain, 3n, {
            ...opening,
            proof: { ...proof, tree: { ...proof.tree, root: [] } },
          });
          await assert.rejects(
            () =>
              discoverStaticBatch(origin, client, config, [
                span,
                { ...span, nonce: 1n, rootRef: bad.ref },
              ]),
            /proof|node|trie/i,
          );
          assert.equal(outboxReads, 4);
          const published = await verifyPublishedRange(
            origin,
            client,
            config,
            span,
            historical.ref,
          );
          assert.equal(decodeAcceptedOpening(published.proof).height, 6n);
          await assert.rejects(
            () => verifyPublishedRange(origin, client, config, span, bad.ref),
            /proof|node|trie/i,
          );
        },
      );
    },
  );
});
