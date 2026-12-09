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
  sliceHex,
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
} from "./static-execution.ts";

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
    finality: { checkpoint: Hash; publicValues: Hex; proof: Hex };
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
    v.finality,
  );
  assert.deepEqual(result, { manifest: v.manifest, objects: v.objects });
});

test("static wallet discovery and execution", async (t) => {
  const v: { tree: Hash; first: Hash; next: Hash; nextRoot: Hash; objects: Record<string, Hash> } =
    JSON.parse(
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
  const server = createServer((req, res) => {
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
    finality: zeroAddress,
    registry: zeroAddress,
    settlement: zeroAddress,
    network: zeroHash,
    instance: zeroHash,
    settlementProfile: zeroHash,
  };
  let cold = false;
  const finalized = new Set<Hash>();
  const settlementReplies = new Map<bigint, Hash>();
  let settlementReads = 0;
  const client = createPublicClient({
    transport: custom({
      request: async ({ method, params }) => {
        if (method === "eth_chainId") return toHex(1);
        if (method === "eth_getBlockByNumber") {
          assert.equal(params[0], "0x0");
          return { hash: v.tree };
        }
        assert.equal(method, "eth_call");
        if (params[0].data.startsWith(getFunctionSelector("authenticatedRoots(bytes32)")))
          return encodeAbiParameters(parseAbiParameters("bool,bytes32"), [!cold, zeroHash]);
        if (cold) {
          if (params[0].data.startsWith(getFunctionSelector("readAcceptedRecord(uint64)"))) {
            settlementReads++;
            return settlementReplies.get(BigInt("0x" + params[0].data.slice(10)));
          }
          if (params[0].data.startsWith(getFunctionSelector("registered(bytes32)")))
            return toHex(1, { size: 32 });
          if (
            params[0].data.startsWith(
              getFunctionSelector("authenticateAcceptedFinality(bytes32,bytes32,bytes)"),
            )
          )
            return "0x";
          if (params[0].data.startsWith(getFunctionSelector("isAcceptedFinalized(bytes32)")))
            return toHex(finalized.has(sliceHex(params[0].data, 4)) ? 1 : 0, { size: 32 });
          return toHex(0, { size: 32 }); // route addresses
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
      // A valid static record and finality material can arrive before the target RPC has installed it.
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
          {
            checkpoint: zeroHash,
            publicValues: encodeAbiParameters(
              parseAbiParameters("bytes32,address,bytes32,bytes32,bytes32,bytes32"),
              [
                config.network,
                config.settlement,
                config.instance,
                config.settlementProfile,
                zeroHash,
                acceptedID,
              ],
            ),
            proof: "0x",
          },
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
      assert.equal(firstUse.length, 2);
      assert.equal(
        firstUse[0].data.slice(0, 10),
        getFunctionSelector("authenticateAcceptedFinality(bytes32,bytes32,bytes)"),
      );
      const second = stage(3n);
      settlementReplies.set(3n, second.recordReply(second.acceptedID));
      const sharedRoot = await discoverStaticBatch(origin, client, config, [
        { ...wanted, rootRef: first.ref },
        { ...wanted, nonce: 1n, rootRef: second.ref },
      ]);
      assert.equal(sharedRoot.transactions.length, 2);
      assert.deepEqual(sharedRoot.transactions[0], firstUse[0]);

      // Both IDs have finality. Only the older evidence can be read at its claimed settlement height.
      finalized.add(first.acceptedID);
      finalized.add(second.acceptedID);
      settlementReplies.set(3n, second.recordReply(zeroHash));
      const protectedRequest = {
        ...wanted,
        expectedMessageID: bridgeMessageID(v.objects[dir + "/messages/0"]),
        requireGenericSuccess: true,
      };
      objects.set(dir + "/latest.json", json({ rootRef: second.ref, rootIdentity: v.nextRoot }));
      catalog("v1/root-evidence/" + v.nextRoot, first.ref);
      const fallback = await discoverStaticExecution(origin, client, config, protectedRequest);
      assert.equal(fallback.rootRef, first.ref);
      assert.equal(fallback.transactions.length, 1);
      assert.equal(fallback.transactions[0].data.slice(10), firstUse[1].data.slice(10));
    },
  );
});
