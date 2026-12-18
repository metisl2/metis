import assert from "node:assert/strict";
import { once } from "node:events";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import test from "node:test";
import {
  createPublicClient,
  custom,
  decodeAbiParameters,
  stringToHex,
  encodeAbiParameters,
  getFunctionSelector,
  hexToBytes,
  keccak256,
  parseAbiParameters,
  toHex,
  zeroAddress,
  zeroHash,
  type Hash,
  type Hex,
} from "viem";
import { bridgeMessageID, rootIdentityType } from "./bridge.ts";
import { StaticReader } from "./static-reader.ts";
import {
  discoverStaticBatch,
  discoverStaticExecution,
  staticExecution,
  staticRootObjects,
  rootProofCodec,
  receiverAt,
} from "./static-execution.ts";

test("solvency and execution select the Genesis receiver at the same L1 boundary", () => {
  const deployment = { Account: zeroAddress, CodeHash: zeroHash };
  const receiver = { Proxy: deployment, Implementation: deployment };
  const upgrade = {
    ActivationBlock: 364,
    Implementation: { ...deployment, CodeHash: keccak256("0x01") },
  };
  assert.deepEqual(receiverAt(receiver, upgrade, 363n), receiver);
  assert.deepEqual(receiverAt(receiver, upgrade, 364n), {
    Proxy: receiver.Proxy,
    Implementation: upgrade.Implementation,
  });
  assert.deepEqual(receiverAt(receiver, { ...upgrade, ActivationBlock: 0 }, 600n), receiver);
});

test("RootProof is one dynamic tuple, including the outer offset", () => {
  const vectors = JSON.parse(
    readFileSync(new URL("../spec/testvectors/executor/root-proof.json", import.meta.url), "utf8"),
  );
  for (const v of vectors) {
    const raw = encodeAbiParameters(rootProofCodec, [{ ...v, height: BigInt(v.height) }]);
    assert.equal(raw, v.encoded);
    assert.equal(keccak256(raw), v.digest);
    assert.equal(
      keccak256(
        encodeAbiParameters(parseAbiParameters("bytes32,bytes32"), [
          keccak256(stringToHex("METIS_ROOT_EVIDENCE_V1")),
          v.digest,
        ]),
      ),
      v.evidenceID,
    );
  }
  assert.equal(hexToBytes(vectors[0].encoded).length, 320);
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
      BatchID: Hash;
      Outbox: { present: boolean; identity: Hash; root: Hash; count: number };
    };
    acceptedID: Hash;
    profile: Hash;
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
    [a.BatchID, v.profile, post],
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
    dispatcher: zeroAddress,
    receiver: {
      Proxy: { Account: zeroAddress, CodeHash: keccak256("0x01") },
      Implementation: { Account: zeroAddress, CodeHash: keccak256("0x01") },
    },
    settlementDeployment: {
      Proxy: { Account: zeroAddress, CodeHash: keccak256("0x01") },
      Implementation: { Account: zeroAddress, CodeHash: keccak256("0x01") },
    },
    registry: zeroAddress,
    settlement: zeroAddress,
    network: zeroHash,
    instance: zeroHash,
    settlementProfile: zeroHash,
  };
  let cold = false;

  const settlementReplies = new Map<bigint, Hash>();
  let settlementReads = 0;
  const client = createPublicClient({
    transport: custom({
      request: async ({ method, params }) => {
        if (method === "eth_chainId") return toHex(1);
        if (method === "eth_getBlockByNumber") {
          return { hash: v.tree, number: "0x1" };
        }
        assert.deepEqual(params[1 + (method === "eth_getStorageAt" ? 1 : 0)], {
          blockHash: v.tree,
          requireCanonical: true,
        });
        if (method === "eth_getStorageAt") return zeroHash;
        if (method === "eth_getCode") return "0x01";
        assert.equal(method, "eth_call");
        if (
          [
            "settlement()",
            "historyRegistry()",
            "network()",
            "settlementInstance()",
            "settlementProfile()",
          ].some((fn) => params[0].data.startsWith(getFunctionSelector(fn)))
        )
          return zeroHash;
        if (params[0].data.startsWith(getFunctionSelector("authenticatedRoots(bytes32)")))
          return encodeAbiParameters(parseAbiParameters("bool,bytes32"), [!cold, zeroHash]);
        if (cold) {
          if (params[0].data.startsWith(getFunctionSelector("readAcceptedRecord(uint64)"))) {
            settlementReads++;
            return settlementReplies.get(BigInt("0x" + params[0].data.slice(10)));
          }
        }
        return "0x";
      },
    }),
  });
  const wanted = { tree: v.tree, epoch: 0n, nonce: 0n };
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
    const expectedMessageID = bridgeMessageID(v.objects[dir + "/messages/0"]);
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
      requireGenericSuccess: true,
    });
    const protectedTx = protectedPlan.transactions[0];
    assert.equal(
      protectedTx.data.slice(0, 10),
      getFunctionSelector(
        "executeGenericOrRevert((bytes32,bytes32,uint32,uint64,uint64,uint64,uint64,uint64,bytes32),(uint64,bytes32,bytes[],(bytes[],bytes[])),bytes,bytes32[])",
      ),
    );
    assert.equal(protectedTx.data.slice(10), selected.transactions[0].data.slice(10));
    objects.set(
      "v1/rootrefs/" + v.next + ".bin",
      hexToBytes(v.objects["v1/rootrefs/" + v.next + ".bin"]),
    );
    const range = await discoverStaticExecution(origin, client, config, { ...wanted, width: 2n });
    assert.equal(range.rootRef, v.next);
    assert.equal(range.transactions.length, 1);
    assert.equal(
      range.transactions[0].data.slice(0, 10),
      getFunctionSelector(
        "executeRange((bytes32,bytes32,uint32,uint64,uint64,uint64,uint64,uint64,bytes32),(uint64,bytes32,bytes[],(bytes[],bytes[])),bytes[],bytes32[])",
      ),
    );
    const batch = await discoverStaticBatch(origin, client, config, [
      { ...wanted, nonce: 1n },
      wanted,
    ]);
    assert.deepEqual(batch.rootRefs, [v.next, v.next]);
    assert.equal(batch.transactions.length, 1);
    assert.equal(batch.transactions[0].data, v.batch.cached);
    await assert.rejects(
      () =>
        discoverStaticBatch(origin, client, config, [
          { ...wanted, width: 2n },
          { ...wanted, nonce: 1n },
        ]),
      /overlapping source positions/,
    );
  });
  await t.test(
    "cold wallet checks the installed Accepted and only funds the selected root opening",
    async () => {
      // A valid static record can arrive before the target RPC has installed it.
      cold = true;
      const [identity] = decodeAbiParameters(
        [rootIdentityType],
        v.objects[`v1/roots/${v.nextRoot}/root.bin`],
      );
      const anchor =
        "(uint64 consensusHeight,bytes32 consensusBlockID,bytes32 consensusStateRoot,uint64 executionHeight,bytes32 executionBlockHash,bytes32 executionStateRoot,(bool present,bytes32 identity,bytes32 root,uint64 count) outbox)";
      function stage(height: bigint) {
        const post = {
          consensusHeight: height,
          consensusBlockID: zeroHash,
          consensusStateRoot: zeroHash,
          executionHeight: height,
          executionBlockHash: zeroHash,
          executionStateRoot: zeroHash,
          outbox: {
            present: true,
            identity: identity.sourceDomain,
            count: identity.rootGlobalCount,
            root: identity.root,
          },
        };
        const acceptedID = keccak256(
          encodeAbiParameters(
            parseAbiParameters(`bytes32,bytes32,bytes32,bytes32,bytes32,${anchor}` as const),
            [
              keccak256(stringToHex("METIS_ACCEPTED_V1")),
              config.network,
              config.instance,
              zeroHash,
              config.settlementProfile,
              post,
            ],
          ),
        );
        const staged = staticRootObjects(
          identity,
          { height, acceptedID, outboxAccount: [], tree: { count: [], root: [] } },
          [zeroHash, config.settlementProfile, post],
        );
        for (const [key, value] of Object.entries(staged.objects))
          objects.set(key, hexToBytes(value));
        const recordReply = (id: Hash) =>
          encodeAbiParameters(parseAbiParameters(`bytes32,bytes32,${anchor},bytes32` as const), [
            zeroHash,
            config.settlementProfile,
            post,
            id,
          ]);
        return { ref: staged.manifest.rootRef, acceptedID, recordReply };
      }
      const first = stage(2n);
      settlementReplies.set(2n, first.recordReply(zeroHash));
      await assert.rejects(
        () => staticExecution(origin, client, config, wanted, first.ref),
        /differs from target settlement/,
      );
      assert.equal(settlementReads, 1);
      settlementReplies.set(2n, first.recordReply(first.acceptedID));
      const firstUse = await staticExecution(origin, client, config, wanted, first.ref);
      assert.equal(firstUse.length, 1);
      const second = stage(3n);
      settlementReplies.set(3n, second.recordReply(second.acceptedID));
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
      settlementReplies.set(2n, first.recordReply(zeroHash));
      assert.equal(
        (await discoverStaticExecution(origin, client, config, wanted)).rootRef,
        second.ref,
      );
      objects.set(livePath, json(null));
      await assert.rejects(() => discoverStaticExecution(origin, client, config, wanted));
      objects.delete(livePath);
      settlementReplies.set(2n, first.recordReply(first.acceptedID));
      const sharedRoot = await discoverStaticBatch(origin, client, config, [
        { ...wanted, rootRef: first.ref },
        { ...wanted, nonce: 1n, rootRef: second.ref },
      ]);
      assert.equal(sharedRoot.transactions.length, 1);
      assert.equal(first.acceptedID, v.batch.acceptedID);
      assert.equal(sharedRoot.transactions[0].data, v.batch.first);
      settlementReplies.set(3n, second.recordReply(zeroHash));
      const protectedRequest = {
        ...wanted,
        expectedMessageID: bridgeMessageID(v.objects[dir + "/messages/0"]),
        requireGenericSuccess: true,
      };
      objects.set(dir + "/latest.json", json({ rootRef: second.ref, rootIdentity: v.nextRoot }));
      catalog("v1/root-evidence/" + v.nextRoot, first.ref);
      envelopeReads = 0;
      const fallback = await discoverStaticExecution(origin, client, config, protectedRequest);
      assert.equal(envelopeReads, 1);
      assert.equal(fallback.rootRef, first.ref);
      assert.equal(fallback.transactions.length, 1);
      assert.equal(fallback.transactions[0].data.slice(10), firstUse[0].data.slice(10));
      corruptNextEnvelope = true;
      const retry = await discoverStaticExecution(origin, client, config, protectedRequest);
      assert.equal(retry.rootRef, first.ref);
      assert.equal(envelopeReads, 3);
    },
  );
});
