import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import {
  createPublicClient,
  custom,
  decodeFunctionData,
  erc20Abi,
  encodeFunctionData,
  encodeAbiParameters,
  fromRlp,
  parseAbiParameters,
  toEventSelector,
  type TransactionReceipt,
  getAddress,
  hexToBytes,
  toHex,
  zeroHash,
  type Address,
  type PublicClient,
  zeroAddress,
  type Hex,
} from "viem";
import {
  estimateWalletTransaction,
  outboxABI,
  parseBridgeReceipt,
  parseWalletMessage,
  prepareAssetSend,
  prepareGenericSend,
  transactionEffect,
  observeAttempt,
  type Direction,
} from "./wallet.ts";

const address = (n: number): Address => getAddress(toHex(n, { size: 20 }));
const escrow = address(3),
  outbox = address(4),
  token = address(5);
const domain = toHex(11, { size: 32 }),
  commitment = toHex(12, { size: 32 });
const assetVectors = JSON.parse(
  readFileSync(new URL("../spec/testvectors/bridge/asset.json", import.meta.url), "utf8"),
);
const genericVectors = JSON.parse(
  readFileSync(new URL("../spec/testvectors/bridge/generic.json", import.meta.url), "utf8"),
);
test("event prices are separate from canonical envelopes and positional identity", () => {
  for (const v of [...assetVectors, ...genericVectors]) {
    const direction: Direction = v.descriptor.direction ? "m2e" : "e2m";
    const context = { domain: v.sourceDomain, direction, nonce: 7n };
    assert.equal(parseWalletMessage(v.canonical, context).messageID, v.messageID);
    assert.notEqual(
      parseWalletMessage(v.canonical, { ...context, nonce: 8n }).messageID,
      v.messageID,
    );
    const log = { address: outbox, ...v.event };
    const nextID = parseWalletMessage(v.canonical, { ...context, nonce: 8n }).messageID;
    const next = { ...log, topics: log.topics.with(1, nextID).with(2, toHex(8n, { size: 32 })) };
    const source = { status: "success" as const, logs: [log, { ...log, address: token }, next] };
    const parsed = parseBridgeReceipt(source, outbox, context);
    assert.equal(parsed.length, 2);
    assert.equal(parsed[0].messageID, v.messageID);
    assert.equal(parsed[1].messageID, nextID);
    for (const logs of [
      [log, { ...log, address: token }, log],
      [next, log],
    ]) {
      assert.throws(() => parseBridgeReceipt({ ...source, logs }, outbox, context), /positions/);
    }
    assert.equal(parsed[0].feeAmount, 10n);
    assert.equal(parsed[0].feeVersion, 9n);
    const changed = hexToBytes(log.data);
    changed[127] = 11;
    const [repriced] = parseBridgeReceipt(
      { ...source, logs: [{ ...log, data: toHex(changed) }] },
      outbox,
      context,
    );
    assert.equal(repriced.messageID, v.messageID);
    assert.equal(repriced.feeAmount, 11n);
    changed[95] = 0;
    assert.throws(
      () =>
        parseBridgeReceipt(
          { ...source, logs: [{ ...log, data: toHex(changed) }] },
          outbox,
          context,
        ),
      /pricing/,
    );
    assert.throws(
      () => parseBridgeReceipt(source, outbox, { ...context, domain: zeroHash }),
      /source event/,
    );
    assert.throws(
      () => parseBridgeReceipt({ ...source, status: "reverted" }, outbox, context),
      /reverted/,
    );
    for (const i of [1, 2, 3])
      assert.throws(() =>
        parseBridgeReceipt(
          { ...source, logs: [{ ...log, topics: log.topics.with(i, zeroHash) }] },
          outbox,
          context,
        ),
      );
  }
});

test("only a matching Dispatcher event attributes execution, cancellation or a refund to this transaction", () => {
  const v = assetVectors[0];
  const message = parseWalletMessage(v.canonical, {
    domain: v.sourceDomain,
    direction: "e2m",
    nonce: 7n,
  });
  assert(message.kind === "asset");
  type Log = TransactionReceipt["logs"][number];
  const event = (sig: string, data: Hex = "0x", indexed: Hex[] = []): Log => ({
    address: outbox,
    topics: [toEventSelector(sig), message.messageID, ...indexed],
    data,
    blockHash: domain,
    blockNumber: 1n,
    transactionHash: commitment,
    transactionIndex: 0,
    logIndex: 0,
    removed: false,
  });
  const execution = event("MessageExecuted(bytes32)");
  const effect = (...logs: Log[]) =>
    transactionEffect({ status: "success", logs }, outbox, message);
  assert.equal(effect(), "skipped");
  assert.equal(
    effect(
      { ...execution, address: token },
      { ...execution, topics: [execution.topics[0]!, zeroHash] },
    ),
    "skipped",
  );
  assert.equal(effect(execution), "executed");
  assert.equal(
    transactionEffect({ status: "reverted", logs: [execution] }, outbox, message),
    "reverted",
  );
  const cancel = (reason: number, cutoff: bigint) =>
    event(
      "AssetCancelled(bytes32,uint8,uint64)",
      encodeAbiParameters(parseAbiParameters("uint8,uint64"), [reason, cutoff]),
    );
  assert.equal(effect(cancel(2, 0n)), "cancelledByRecipient");
  assert.equal(effect(cancel(3, 8n)), "cancelledByRetirement");
  for (const bad of [cancel(2, 8n), cancel(3, 7n), cancel(4, 0n)])
    assert.throws(() => effect(bad), /incorrect cancellation/);
  const refund = (recipient: Address, amount: bigint) =>
    event("PrincipalRefunded(bytes32,address,uint256)", toHex(amount, { size: 32 }), [
      toHex(BigInt(recipient), { size: 32 }),
    ]);
  const { refundRecipient, amount } = message.asset;
  assert.equal(effect(refund(refundRecipient, amount)), "refunded");
  for (const bad of [refund(token, amount), refund(refundRecipient, amount + 1n)])
    assert.throws(() => effect(bad), /incorrect principal refund/);
});

test("an inclusion block can show success by someone else, and a reorg removes attribution", async () => {
  const v = genericVectors[0],
    message = parseWalletMessage(v.canonical, {
      domain: v.sourceDomain,
      direction: "e2m",
      nonce: 7n,
    });
  let canonical = domain,
    delivered = false;
  const reference = { hash: commitment, action: "execute" as const, sender: token };
  const client = {
    getTransactionReceipt: async () => ({
      transactionHash: commitment,
      from: token,
      blockHash: domain,
      blockNumber: 4n,
      status: "success",
      logs: delivered
        ? [
            {
              address: escrow,
              topics: [toEventSelector("MessageExecuted(bytes32)"), message.messageID],
              data: "0x",
            },
          ]
        : [],
    }),
    getBlock: async () => ({ hash: canonical }),
    readContract: async ({ functionName, blockHash }: { functionName: string; blockHash: Hex }) => {
      assert.equal(functionName, "result");
      assert.equal(blockHash, domain);
      return [1, 0n];
    },
  } as unknown as PublicClient;
  const skipped = await observeAttempt(client, escrow, outbox, message, reference);
  assert.equal(skipped.blockResult, 1);
  assert.equal(skipped.effect, "skipped");
  delivered = true;
  const success = await observeAttempt(client, escrow, outbox, message, reference);
  assert.equal(success.effect, "executed");
  canonical = zeroHash;
  const reorg = await observeAttempt(client, escrow, outbox, message, success);
  assert.equal(reorg.status, "replaced");
  assert.equal(reorg.effect, undefined);
  assert.equal(reorg.blockResult, undefined);
});

test("full source quote determines exact approval and value on both sides", async () => {
  const account = address(21),
    registry = address(22);
  for (const direction of ["e2m", "m2e"] as const) {
    const inbound = direction === "e2m";
    for (const kind of [1, 2, 3, 4]) {
      const native = kind === (inbound ? 1 : 2);
      const l1 = kind === 1 ? zeroAddress : token,
        l2 = address(51);
      const spender = native ? zeroAddress : inbound ? escrow : outbox;
      const approvalToken = native ? zeroAddress : inbound ? l1 : l2;
      const value = native ? 105n : 5n;
      const quote = [domain, 4n, 5n, value, approvalToken, spender, 1, false] as const;
      let actual: readonly unknown[] = quote;
      let directions = 3;
      let allowance = 0n;
      let reads = 0;
      const client = {
        getBlock: async () => ({ hash: domain }),
        readContract: async ({ functionName, address, args, blockHash, requireCanonical }: any) => {
          assert.equal(blockHash, domain);
          assert(requireCanonical);
          if (functionName === "route") {
            assert.equal(address, registry);
            assert.deepEqual(args, [commitment]);
            return [l1, l2, kind, 18, 9, directions];
          }
          if (functionName === "quoteAsset") {
            assert.equal(address, outbox);
            assert.deepEqual(args, [
              {
                mappingCommitment: commitment,
                amount: 100n,
                recipient: account,
                refundRecipient: token,
              },
            ]);
            return actual;
          }
          assert.equal(functionName, "allowance");
          assert.equal(address, approvalToken);
          assert.deepEqual(args, [account, spender]);
          reads++;
          return allowance;
        },
      } as unknown as PublicClient;
      const input = {
        direction,
        account,
        outbox,
        registry,
        escrow,
        domain,
        mappingCommitment: commitment,
        amount: 100n,
        recipient: account,
        refundRecipient: token,
      };
      if (kind === 4) {
        directions = inbound ? 1 : 2;
        await assert.rejects(prepareAssetSend(client, input), /source route/);
        assert.equal(reads, 0);
        directions = 3;
      }
      const plan = await prepareAssetSend(client, input);
      assert.equal(plan.transaction.value, value);
      assert.equal(plan.legacyToken, kind === 4 ? l2 : undefined);
      const send = decodeFunctionData({ abi: outboxABI, data: plan.transaction.data });
      assert.deepEqual(send.args, [
        { mappingCommitment: commitment, amount: 100n, recipient: account, refundRecipient: token },
        domain,
        4n,
      ]);
      assert.equal(reads, native ? 0 : 1);
      assert.equal(!!plan.approval, !native);
      if (!native) {
        assert.equal(plan.approval!.to, approvalToken);
        assert.deepEqual(decodeFunctionData({ abi: erc20Abi, data: plan.approval!.data }).args, [
          spender,
          100n,
        ]);
        allowance = 100n;
        assert.equal((await prepareAssetSend(client, input)).approval, undefined);
      }
      for (const [i, bad] of [
        [0, zeroHash],
        [1, 0n],
        [3, value + 1n],
        [4, registry],
        [5, registry],
        [6, 0],
        [6, 2],
        [6, 3],
        [7, true],
      ] as const) {
        actual = (quote as readonly unknown[]).with(i, bad);
        await assert.rejects(prepareAssetSend(client, input));
      }
      for (const change of [
        { amount: 0n },
        { recipient: zeroAddress },
        { refundRecipient: zeroAddress },
      ])
        await assert.rejects(
          prepareAssetSend(client, { ...input, ...change }),
          /positive principal/,
        );
    }
  }
});

test("Generic quote binds actual byte count, target gas, domain and fee version", async () => {
  let enabled = true,
    paused = false;
  const client = {
    getBlock: async () => ({ hash: domain }),
    readContract: async ({ functionName, args, blockHash, requireCanonical }: any) => {
      assert.equal(blockHash, domain);
      assert(requireCanonical);
      if (functionName === "maxTargetGas") return 23n;
      if (functionName === "maxDataBytes") return 2n;
      assert.equal(functionName, "quoteGeneric");
      assert.deepEqual(args, [23n, 2n]);
      return [domain, 3n, 77n, enabled, paused];
    },
  } as unknown as PublicClient;
  const input = { outbox, domain, target: token, data: "0x1234" as const, targetGas: 23n };
  const { transaction } = await prepareGenericSend(client, input);
  assert.equal(transaction.value, 77n);
  assert.deepEqual(decodeFunctionData({ abi: outboxABI, data: transaction.data }).args, [
    token,
    input.data,
    23n,
    domain,
    3n,
  ]);
  for (const change of [
    { targetGas: 24n },
    { data: "0x123456" as Hex },
    { target: zeroAddress },
    { targetGas: 0n },
    { domain: zeroHash },
  ])
    await assert.rejects(prepareGenericSend(client, { ...input, ...change }));
  enabled = false;
  await assert.rejects(prepareGenericSend(client, input), /disabled/);
  enabled = true;
  paused = true;
  await assert.rejects(prepareGenericSend(client, input), /paused/);
});

test("Ethereum wallet simulates the exact gas and fee terms before returning a quote", async () => {
  const payer = address(91);
  const to = address(92);
  let simulated = false;
  const client = createPublicClient({
    transport: custom({
      async request({ method, params }) {
        switch (method) {
          case "eth_getBlockByNumber":
            return { baseFeePerGas: "0x64" };
          case "eth_maxPriorityFeePerGas":
            return "0x3";
          case "eth_estimateGas":
            return "0x45678";
          case "eth_call":
            assert.deepEqual(params[0], {
              from: payer,
              to,
              data: "0x1234",
              value: "0x0",
              gas: "0x45678",
              maxPriorityFeePerGas: "0x3",
              maxFeePerGas: "0x7b",
            });
            simulated = true;
            return "0x";
          default:
            throw Error(method);
        }
      },
    }),
  });
  const quote = await estimateWalletTransaction(client, 1, false, payer, {
    to,
    data: "0x1234",
    value: 0n,
  });
  assert.equal(quote.gas, 0x45678n);
  assert.equal(simulated, true);
});

test("check the Metis DA meter and balance for each approval and asset send", async () => {
  const sender = address(9);
  const approval = encodeFunctionData({
    abi: erc20Abi,
    functionName: "approve",
    args: [outbox, 51n],
  });
  const send = encodeFunctionData({
    abi: outboxABI,
    functionName: "sendAsset",
    args: [
      { mappingCommitment: domain, amount: 51n, recipient: sender, refundRecipient: sender },
      domain,
      1n,
    ],
  });
  for (const [to, data, value, units, da, required] of [
    [token, approval, 0n, 196n, 588n, 120588n],
    [outbox, send, 13n, 324n, 972n, 120985n],
  ] as const) {
    let changes: Record<string, Hex | undefined> = {};
    const client = createPublicClient({
      transport: custom({
        request: async ({ method, params }) => {
          if (method === "eth_getBlockByNumber") return { baseFeePerGas: "0x1", transactions: [] };
          if (method === "eth_maxPriorityFeePerGas") return "0x1";
          if (method === "eth_getTransactionCount") return "0x1";
          assert.equal(method, "metis_estimateTransactionFees");
          const fields = fromRlp(("0x" + params[1].slice(4)) as Hex);
          assert.ok(Array.isArray(fields));
          assert.deepEqual(fields.slice(5), [
            to,
            value ? "0x0d" : "0x",
            data,
            [],
            "0x",
            "0x",
            "0x",
          ]);
          return {
            parentBlockId: domain,
            height: "0x2d",
            executionTime: "0x3",
            estimatedOpenTime: "0x2",
            productionSource: "validator",
            coinbase: address(33),
            protocolVersion: "0x1",
            gas: toHex(60000n),
            executionFeeBudget: toHex(120000n),
            daGasUsed: toHex(units),
            daGasPrice: "0x3",
            daFee: toHex(da),
            requiredBalance: toHex(required),
            estimatedTotalNetworkFee: toHex(120000n + da),
            ...changes,
          };
        },
      }),
    });
    const price = () => estimateWalletTransaction(client, 1088, true, sender, { to, value, data });
    assert.equal((await price()).da, da);
    const quoteAt = (rate: bigint) => ({
      daGasPrice: toHex(rate),
      daFee: toHex(rate * units),
      requiredBalance: toHex(120000n + value + rate * units),
      estimatedTotalNetworkFee: toHex(120000n + rate * units),
    });
    changes = quoteAt(0n);
    assert.equal((await price()).da, 0n);
    for (const invalid of [
      { daFee: "0x0" },
      {
        daGasUsed: "0x1",
        daFee: "0x3",
        requiredBalance: toHex(120003n + value),
        estimatedTotalNetworkFee: toHex(120003n),
      },
      { daGasPrice: undefined },
      { daGasUsed: undefined },
      { requiredBalance: "0x1" },
      quoteAt(1n << 64n),
      { daFee: "0x" },
      { estimatedTotalNetworkFee: toHex(da - 1n) },
      { estimatedTotalNetworkFee: toHex(120001n + da) },
    ] as const) {
      changes = invalid;
      await assert.rejects(price, /Metis fee estimate/);
    }
  }
});
