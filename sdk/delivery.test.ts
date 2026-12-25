import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";
import { createMPT, createMerkleProof } from "@ethereumjs/mpt";
import {
  decodeAbiParameters,
  decodeFunctionData,
  encodeAbiParameters,
  hexToBytes,
  keccak256,
  parseAbiParameters,
  stringToHex,
  toHex,
  toRlp,
  zeroHash,
  type Hash,
  type Hex,
  type PublicClient,
} from "viem";
import { bridgeTreeSlot } from "./bridge.ts";
import {
  type HistoryRoute,
  prepareCancellation,
  prepareExecution,
  prepareFromHistory,
  messageView,
} from "./delivery.ts";
import { contracts, encodeDelivery } from "./static-execution.ts";
import { outboxRootSlot } from "./outbox-opening.ts";
import { parseWalletMessage } from "./wallet.ts";

const word = (n: number) => toHex(n, { size: 32 }),
  address = (n: number) => toHex(n, { size: 20 });
const key = (h: Hex) => hexToBytes(keccak256(h));
const payer = address(28),
  outbox = address(20),
  dispatcher = address(21),
  id = word(53),
  sourceHead = word(52),
  targetHead = word(51),
  code = word(50);
async function fixture(direction: "m2e" | "e2m", kind: "asset" | "generic") {
  const inbound = direction === "e2m";
  const v = JSON.parse(
    readFileSync(new URL("../spec/testvectors/bridge/" + kind + ".json", import.meta.url), "utf8"),
  )[inbound ? 0 : 1];
  const domain: Hash = v.sourceDomain;
  const msg = parseWalletMessage(v.canonical, { nonce: 0n, direction, domain });
  const root = keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,bytes32,uint64,address,uint8,bytes"), [
      keccak256(stringToHex("METIS_MESSAGE_ID_V1")),
      domain,
      0n,
      v.message.sourceSender,
      v.messageType,
      v.payload,
    ]),
  );
  const storage = await createMPT(),
    state = await createMPT();
  const keys = [bridgeTreeSlot(domain), outboxRootSlot(domain, 0n)];
  await storage.put(key(keys[0]), hexToBytes(toRlp(toHex((1n << 64n) + 5n))));
  await storage.put(key(keys[1]), hexToBytes(toRlp(root)));
  await state.put(key(outbox), hexToBytes(toRlp(["0x01", "0x", toHex(storage.root()), code])));
  const stateRoot = toHex(state.root());
  const proof = async (t: typeof state, keyHash: Hex) =>
    (await createMerkleProof(t, key(keyHash)))
      .filter((b, i) => i === 0 || b.length >= 32)
      .map((b) => toHex(b));
  const accountProof = await proof(state, outbox);
  const storageProof = await Promise.all(
    keys.map(async (key) => ({ key, proof: await proof(storage, key) })),
  );
  const flags = {
    code: 0,
    cutoff: 0n,
    debit: 1,
    paused: false,
    retired: false,
    cache: false,
    wrongCode: false,
    missing: false,
    stale: false,
    changing: false,
    latestTarget: targetHead,
  };
  const simulated: { account?: Hex; data: Hex }[] = [];
  const source = {
    getBlock: async () => ({
      hash: sourceHead,
      stateRoot: flags.stale ? zeroHash : stateRoot,
      number: 10n,
    }),
    readContract: async (r: Read) => {
      assert.equal(r.blockHash, sourceHead);
      assert(r.requireCanonical);
      if (r.functionName === "latestAcceptedHeight") return 0n;
      if (r.functionName === "latest") return {};
      if (r.functionName === "identity") return id;
      if (r.functionName === "getOrigin") return { blockHash: word(80), stateRoot };
      assert.equal(r.address, outbox);
      if (r.functionName === "checkpoint") return [root, 1n, 5n];
      if (r.functionName === "debit") return flags.debit;
      assert.fail(r.functionName);
    },
    getLogs: async ({ fromBlock, toBlock }: { fromBlock: bigint; toBlock: bigint }) => {
      assert.equal(fromBlock, 2n);
      assert.equal(toBlock, 10n);
      return [
        {
          address: outbox,
          args: {
            messageID: root,
            sourceSender: v.message.sourceSender,
            nonce: 0n,
            messageType: v.messageType,
            payload: v.payload,
            feeVersion: 1n,
            feeAmount: 10n,
          },
        },
      ];
    },
    getProof: async (r: Read & { storageKeys: Hex[] }) => {
      assert(inbound);
      assert.equal(r.address, outbox);
      assert.equal(r.blockHash, sourceHead);
      assert(r.requireCanonical);
      assert.deepEqual(r.storageKeys, keys);
      return { accountProof, storageProof: flags.missing ? storageProof.slice(1) : storageProof };
    },
  } as unknown as PublicClient;
  const target = {
    getChainId: async () => 1,
    getBlock: async (r?: { blockNumber?: bigint; blockHash?: Hash }) => ({
      hash: r?.blockHash ?? (r?.blockNumber === 0n ? word(1) : flags.latestTarget),
      stateRoot,
    }),
    getCode: async () => (flags.wrongCode ? "0x02" : "0x01"),
    readContract: async (r: Read) => {
      if (r.blockHash === word(80) && r.functionName === "result") return [0, 0n];
      assert.equal(r.blockHash, targetHead);
      assert(r.requireCanonical);
      switch (r.functionName) {
        case "settlement":
          return address(22);
        case "historyRegistry":
          return address(25);
        case "network":
          return word(3);
        case "settlementInstance":
          return word(4);
        case "paused":
          return flags.paused;
        case "isExecutableTarget":
          return true;
        case "result":
          return [flags.code, flags.cutoff];
        case "receiveRoute":
          return flags.retired ? [2, 1n] : [1, 0n];
        case "authenticatedRoots":
          assert.deepEqual(r.args, [1n, root]);
          return flags.cache ? word(1) : zeroHash;
        case "hub":
          return outbox;
        case "hubCodeHash":
          return flags.wrongCode ? zeroHash : code;
        case "getOrigin":
          assert.deepEqual(r.args, [id]);
          return { blockHash: sourceHead, stateRoot };
        case "latest":
          return {};
        case "identity":
          return id;
        case "latestAcceptedHeight":
          return 8n;
        case "readAcceptedRecord":
          return [
            {
              postAnchor: {
                consensusHeight: 8n,
                executionBlockHash: sourceHead,
                executionStateRoot: stateRoot,
                outbox: { present: true, identity: domain, count: 1n, root },
              },
            },
            id,
          ];
        default:
          assert.fail(r.functionName);
      }
    },
    call: async (tx: {
      to: Hex;
      account?: Hex;
      value: bigint;
      data: Hex;
      blockHash: Hash;
      requireCanonical: boolean;
    }) => {
      assert.equal(tx.to, dispatcher);
      assert.equal(tx.value, 0n);
      assert.equal(tx.blockHash, targetHead);
      assert(tx.requireCanonical);
      if (flags.changing) throw Error("head changed");
      simulated.push(tx);
    },
  } as unknown as PublicClient;
  const route: HistoryRoute & { sourceDispatcher: Hex } = {
    sourceDispatcher: address(24),
    source,
    target,
    direction,
    outbox,
    dispatcher,
    capacity: 5n,
    domain,
    settlement: address(22),
    l1Origin: address(23),
    fromBlock: 2n,
  };
  return { route, msg, flags, simulated, accountProof, storageProof };
}
type Read = {
  address: Hex;
  blockHash: Hash;
  requireCanonical: boolean;
  functionName: string;
  args?: readonly unknown[];
};

for (const d of ["e2m", "m2e"] as const) {
  test(
    d + " independently prepares a self-funded retry from source logs and a pinned anchor",
    async (t) => {
      const { route, msg, flags, simulated, accountProof, storageProof } = await fixture(
        d,
        "generic",
      );
      assert.equal(msg.kind, "generic");
      let misses = 0;
      if (d === "m2e") {
        t.mock.method(globalThis, "fetch", async () => {
          misses++;
          return new Response(null, { status: 503 });
        });
        route.static = {
          mirrors: [new URL("https://mirror.invalid")],
          route: {
            chainId: 1,
            genesisHash: word(1),
            dispatcher,
            registry: address(25),
            settlement: route.settlement,
            network: word(3),
            instance: word(4),
            receiver: { Account: dispatcher, CodeHash: keccak256("0x01") },
            settlementDeployment: { Account: route.settlement, CodeHash: keccak256("0x01") },
          },
        };
      }
      const tx = await prepareExecution(route, msg, { account: payer, gasFloor: 700000n });
      assert.equal(simulated[0].account, payer);
      assert.equal(simulated[0].data, tx.data);
      const call = decodeFunctionData({ abi: contracts, data: tx.data });
      assert.equal(call.functionName, "executeMessages");
      const [[part], floor, all] = call.args;
      assert.equal(floor, 700000n);
      assert(all);
      assert.equal(part.rootCount, 1n);
      assert.equal(part.startNonce, 0n);
      assert.deepEqual(part.auxiliaryHashes, []);
      assert.equal(part.messages[0].sourceSender, msg.sourceSender);
      if (d === "e2m") {
        const opened = decodeAbiParameters(
          parseAbiParameters("bytes32,bytes[],bytes[],bytes[]"),
          part.rootProof,
        );
        assert.deepEqual(opened, [
          id,
          accountProof,
          storageProof[0].proof,
          storageProof[1].proof.slice(1),
        ]);
        flags.missing = true;
        await assert.rejects(prepareExecution(route, msg), /storage openings/);
        flags.missing = false;
        flags.wrongCode = true;
        await assert.rejects(prepareExecution(route, msg), /account mismatch/);
        flags.wrongCode = false;
      } else {
        assert(misses > 0);
        assert.equal(
          part.rootProof,
          encodeAbiParameters(parseAbiParameters("uint64,bytes32"), [8n, id]),
        );
        flags.wrongCode = true;
        await assert.rejects(prepareExecution(route, msg), /proxy code/);
        flags.wrongCode = false;
        route.static!.route.chainId = 2;
        await assert.rejects(prepareExecution(route, msg), /invalid target chain/);
        route.static!.route.chainId = 1;
      }
      await assert.rejects(prepareCancellation(route, msg, { account: payer }), /recipient/);
      flags.stale = true;
      await assert.rejects(prepareExecution(route, msg), /unverified source/);
      flags.stale = false;
      flags.changing = true;
      await assert.rejects(prepareExecution(route, msg), /head changed/);
      flags.changing = false;
      const cached = { anchor: { cachedBlockHash: sourceHead } };
      await assert.rejects(prepareFromHistory(route, 0n, cached), /not cached/);
      flags.cache = true;
      flags.latestTarget = word(73);
      const cachedCall = decodeFunctionData({
        abi: contracts,
        data: (await prepareFromHistory(route, 0n, { ...cached, targetBlockHash: targetHead }))
          .transaction.data,
      });
      assert.equal(cachedCall.functionName, "executeMessages");
      assert.equal(cachedCall.args[0][0].rootProof, "0x");
      assert.equal(simulated.length, 2);
      if (d === "m2e") {
        const terms = { gasFloor: floor, requireAll: all };
        const { transaction } = await prepareFromHistory(route, 0n, {
          ...terms,
          account: payer,
          anchor: { height: 8n, acceptedID: id },
          targetBlockHash: targetHead,
        });
        assert.equal(transaction.data, encodeDelivery({ ...part, rootProof: "0x" }, terms));
        assert.notEqual(transaction.data, tx.data);
      }
    },
  );
  test(
    d + " recipient and retirement cancellation stay available during delivery restrictions",
    async () => {
      const { route, msg, flags, simulated } = await fixture(d, "asset");
      assert.equal(msg.kind, "asset");
      const account = msg.asset.recipient;
      flags.paused = true;
      await assert.rejects(prepareExecution(route, msg, { account }), /paused/);
      await assert.rejects(prepareCancellation(route, msg, { account: payer }), /recipient/);
      flags.code = 4;
      const disabled = await messageView(route, msg, { account });
      assert.deepEqual(disabled.availableActions, ["cancel"]);
      assert.deepEqual(disabled.waitingReasons, ["disabled"]);
      const tx = await prepareCancellation(route, msg, { account });
      const call = decodeFunctionData({ abi: contracts, data: tx.data });
      assert.equal(call.functionName, "cancelAsset");
      assert.equal(call.args[0].messages.length, 1);
      assert.equal(simulated[0].account, account);
      flags.retired = true;
      await assert.rejects(prepareExecution(route, msg), /retired/);
      assert.deepEqual((await messageView(route, msg)).result, { code: 4, cutoff: 0n });
      assert.deepEqual((await messageView(route, msg, { account: payer })).availableActions, [
        "cancel",
      ]);
      await prepareCancellation(route, msg, { account: payer });
      assert.equal(simulated[1].account, payer);
      flags.code = 3;
      flags.cutoff = 1n;
      await assert.rejects(prepareCancellation(route, msg, { account: payer }), /terminal/);
      assert.deepEqual((await messageView(route, msg)).waitingReasons, ["refund-proof"]);
      const waiting = await messageView(route, msg);
      assert.deepEqual(waiting.confirmation, { chain: "target", blockHash: targetHead });
      flags.debit = 2;
      const paid = await messageView(route, msg);
      assert.deepEqual(paid.availableActions, []);
      assert.deepEqual(paid.confirmation, { chain: "source", blockHash: sourceHead });

      flags.code = 1;
      flags.cutoff = 0n;
      await assert.rejects(messageView(route, msg), /inconsistent/);
    },
  );
}
