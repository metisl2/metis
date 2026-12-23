import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import {
  createPublicClient,
  custom,
  decodeAbiParameters,
  decodeFunctionData,
  encodeAbiParameters,
  encodeEventTopics,
  erc20Abi,
  getAddress,
  hexToBytes,
  getFunctionSelector,
  parseAbi,
  parseAbiParameters,
  toHex,
  zeroHash,
  type Address,
  type Hash,
  type Hex,
} from "viem";
import {
  estimateWalletTransaction,
  messageAppended,
  parseBridgeReceipt,
  parseWalletMessage,
  prepareAssetSend,
  prepareGenericSend,
  type Direction,
} from "./wallet.ts";

const address = (n: number): Address => getAddress(toHex(n, { size: 20 }));
const escrow = address(3),
  outbox = address(4),
  token = address(5);
const domain = toHex(11, { size: 32 }),
  commitment = toHex(12, { size: 32 });
const genericABI = parseAbi([
  "function sendGeneric(address,bytes,uint64,bytes32,uint64) payable returns (bytes32)",
]);
const assetABI = parseAbi([
  "function sendAsset(bytes32,uint32,uint256,address,address,bytes32,uint64) payable returns (bytes32)",
]);

test("known routes enforce direction-specific fees while raw receipts remain inspectable", () => {
  for (const kind of ["asset", "generic"]) {
    const vectors: {
      canonical: Hex;
      messageID: Hash;
      sourceDomain: Hash;
      descriptor: { direction: number };
    }[] = JSON.parse(
      readFileSync(new URL(`../spec/testvectors/bridge/${kind}.json`, import.meta.url), "utf8"),
    );
    for (const v of vectors) {
      const direction: Direction = v.descriptor.direction === 0 ? "e2m" : "m2e";
      const route = { direction, domain: v.sourceDomain };
      assert.equal(parseWalletMessage(v.canonical, route).messageID, v.messageID);
      const changed = hexToBytes(v.canonical);
      changed[255] ^= 1;
      assert.throws(() => parseWalletMessage(toHex(changed), route), /fee basis/);
      changed[255] ^= 1;
      changed[287] ^= 1;
      const raw = toHex(changed);
      assert.notEqual(parseWalletMessage(raw).messageID, v.messageID);
      if (direction === "e2m" && kind === "asset")
        assert.equal(parseWalletMessage(raw, route).fee.serviceGasUnits, 50001n);
      else assert.throws(() => parseWalletMessage(raw, route), /fee basis|fee units/);
    }
  }
});

test("source values and allowance spenders follow the native side of each route", async () => {
  const pairs: [Direction, number, boolean][] = [
    ["e2m", 2, true],
    ["m2e", 2, false],
    ["e2m", 3, false],
    ["m2e", 3, true],
    ["e2m", 1, false],
    ["m2e", 1, false],
  ];
  for (const [direction, kind, native] of pairs) {
    const spender = direction === "e2m" ? escrow : outbox;
    let allowed = 0n,
      version = 3n,
      amountWei = 7n;
    let allowanceReads = 0;
    let height = 3;
    const fixed = () => ({ blockHash: toHex(10 + height, { size: 32 }), requireCanonical: true });
    let paused = false,
      enabled = commitment,
      closure: Hash = zeroHash;
    const client = createPublicClient({
      cacheTime: 0,
      transport: custom(
        {
          async request({ method, params }) {
            if (method === "eth_getBlockByNumber")
              return { hash: fixed().blockHash, number: toHex(height) };
            if (method === "eth_getStorageAt") {
              assert.equal(params[0], outbox);
              assert.deepEqual(params[2], fixed());
              // Solidity route slot tags for domain 11, asset 0 and version 1.
              switch (params[1]) {
                case "0x4379b35f8afc99c04b25086683fca15303959e123e22a4ab51d62969463c6e01":
                  return enabled;
                case "0x340c36e93fe7faaf696ee5b3082682f6e8a9ca23fd6d629071894433f87396e7":
                  return closure;
              }
              throw Error("unexpected Outbox slot");
            }
            assert.equal(method, "eth_call");
            assert.deepEqual(params[1], fixed());
            const [{ data, to }] = params;
            switch (data.slice(0, 10)) {
              case getFunctionSelector("quoteAssetFee(bytes32,uint32)"):
                return encodeAbiParameters(
                  parseAbiParameters("bytes32,bytes32,(uint64,uint256,uint64,uint64)"),
                  [
                    domain,
                    commitment,
                    [
                      version,
                      amountWei,
                      direction === "e2m" ? 544n : 0n,
                      direction === "e2m" ? 50000n : 0n,
                    ],
                  ],
                );
              case getFunctionSelector(
                "checkedRoute((bytes32,uint32,uint8,uint256,address,address))",
              ): {
                const [[id, version, sourceDirection, amount, payee, refundPayee]] =
                  decodeAbiParameters(
                    parseAbiParameters("(bytes32,uint32,uint8,uint256,address,address)"),
                    ("0x" + data.slice(10)) as Hex,
                  );
                assert.deepEqual(
                  [id, version, sourceDirection, amount],
                  [zeroHash, 1, direction === "e2m" ? 0 : 1, 51n],
                );
                if ((direction === "e2m" ? refundPayee : payee) === escrow)
                  throw Error("InvalidMapping");
                assert.deepEqual([payee, refundPayee], [address(9), address(10)]);
                return encodeAbiParameters(
                  parseAbiParameters("(bytes32,address,address,uint8,address,uint8)"),
                  [[commitment, token, address(6), 3, escrow, kind]],
                );
              }
              case getFunctionSelector("allowance(address,address)"):
                allowanceReads++;
                assert.deepEqual(decodeFunctionData({ abi: erc20Abi, data }).args, [
                  address(7),
                  spender,
                ]);
                assert.equal(to, token);
                return toHex(allowed, { size: 32 });
              case getFunctionSelector("sendingPaused()"):
                return toHex(paused ? 1 : 0, { size: 32 });
              default:
                throw Error("unexpected RPC");
            }
          },
        },
        { retryCount: 0 },
      ),
    });
    const input = {
      direction,
      outbox,
      registry: address(8),
      account: address(7),
      escrow,
      assetId: zeroHash,
      mappingVersion: 1,
      amount: 51n,
      recipient: address(9),
      refundRecipient: address(10),
    };
    const quote = await prepareAssetSend(client, input);
    assert.deepEqual(decodeFunctionData({ abi: assetABI, data: quote.transaction.data }).args, [
      zeroHash,
      1,
      51n,
      address(9),
      address(10),
      domain,
      3n,
    ]);
    assert.equal(quote.transaction.to, outbox);
    assert.equal(quote.transaction.value, native ? 58n : 7n);
    assert.equal(allowanceReads, native ? 0 : 1);
    if (!native) {
      assert(quote.approval);
      assert.equal(quote.approval.to, token);
      assert.deepEqual(decodeFunctionData({ abi: erc20Abi, data: quote.approval.data }), {
        functionName: "approve",
        args: [spender, 51n],
      });
      height++;
      allowed = 51n;
      version++;
      amountWei++;
      const updated = await prepareAssetSend(client, input);
      assert.equal(updated.approval, undefined);
      assert.equal(updated.transaction.value, 8n);
      assert.equal(
        decodeFunctionData({ abi: assetABI, data: updated.transaction.data }).args.at(-1),
        4n,
      );
      assert.notEqual(updated.transaction.data, quote.transaction.data);
      allowed = 0n;
      for (const blocked of ["paused", "disabled", "retired"]) {
        height++;
        paused = blocked === "paused";
        enabled = blocked === "disabled" ? zeroHash : commitment;
        closure = blocked === "retired" ? fixed().blockHash : zeroHash;
        await assert.rejects(() => prepareAssetSend(client, input), /sending is/);
      }
    } else assert.equal(quote.approval, undefined);
    height++;
    paused = true;
    await assert.rejects(
      prepareAssetSend(client, { ...input, account: undefined }),
      /sending is paused/,
    );
    height++;
    paused = false;
    const reads = allowanceReads;
    await assert.rejects(
      () =>
        prepareAssetSend(client, {
          ...input,
          ...(direction === "e2m" ? { refundRecipient: escrow } : { recipient: escrow }),
        }),
      /InvalidMapping/,
    );
    assert.equal(allowanceReads, reads);
    await assert.rejects(
      () => prepareAssetSend(client, { ...input, escrow: address(18) }),
      /approved mapping/,
    );
  }
});

test("generic quote binds calldata, target gas, domain, tariff and fee", async () => {
  let paused = false;
  const client = createPublicClient({
    cacheTime: 0,
    transport: custom({
      async request({ method, params }) {
        const height = paused ? 4 : 3;
        const hash = toHex(height, { size: 32 });
        if (method === "eth_getBlockByNumber") return { hash, number: toHex(height) };
        assert.equal(method, "eth_call");
        assert.deepEqual(params[1], { blockHash: hash, requireCanonical: true });
        if (params[0].data === getFunctionSelector("maxTargetGas()"))
          return toHex(19, { size: 32 });
        if (params[0].data === getFunctionSelector("maxDataBytes()")) return toHex(1, { size: 32 });
        if (params[0].data === getFunctionSelector("sendingPaused()"))
          return toHex(paused ? 1 : 0, { size: 32 });
        return encodeAbiParameters(parseAbiParameters("bytes32,uint256,uint64,uint64,uint64"), [
          domain,
          7n,
          3n,
          88n,
          19n,
        ]);
      },
    }),
  });
  const result = await prepareGenericSend(client, {
    outbox,
    target: address(9),
    data: "0x12",
    targetGasLimit: 19n,
  });
  assert.deepEqual([result.maxTargetGas, result.maxDataBytes], [19n, 1n]);
  for (const [data, targetGasLimit] of [
    ["0x1234", 19n],
    ["0x", 20n],
  ] as const)
    await assert.rejects(
      prepareGenericSend(client, { outbox, target: address(9), data, targetGasLimit }),
      /Generic limit exceeded/,
    );
  paused = true;
  await assert.rejects(
    prepareGenericSend(client, { outbox, target: address(9), data: "0x12", targetGasLimit: 19n }),
    /sending is paused/,
  );
  assert.equal(result.transaction.value, 7n);
  assert.deepEqual(decodeFunctionData({ abi: genericABI, data: result.transaction.data }).args, [
    address(9),
    "0x12",
    19n,
    domain,
    3n,
  ]);
});

test("source receipts bind canonical append fields, keep all matching messages and ignore foreign emitters", () => {
  const vectors = ["asset", "generic"].flatMap((kind) => {
    const vectors: {
      sourceDomain: Hash;
      canonical: Hex;
      messageID: Hash;
      message: { sourceNonce: string };
    }[] = JSON.parse(
      readFileSync(
        new URL("../spec/testvectors/bridge/" + kind + ".json", import.meta.url),
        "utf8",
      ),
    );
    return vectors.map((v) => ({ ...v, kind }));
  });
  const logs = vectors.map((v) => ({
    address: outbox,
    topics: encodeEventTopics({
      abi: [messageAppended],
      eventName: "MessageAppended",
      args: {
        messageID: v.messageID,
        sourceDomain: v.sourceDomain,
        sourceNonce: BigInt(v.message.sourceNonce),
      },
    }) as [Hex, Hex, Hex, Hex],
    data: encodeAbiParameters(parseAbiParameters("bytes"), [v.canonical]),
  }));
  const messages = parseBridgeReceipt(
    { status: "success", logs: [{ ...logs[0], address: escrow }, ...logs] },
    outbox,
  );
  assert.deepEqual(
    messages.map((m) => [m.kind, m.messageID]),
    vectors.map((v) => [v.kind, v.messageID]),
  );
  for (const topic of [1, 2, 3]) {
    const log = { ...logs[0], topics: [...logs[0].topics] as [Hex, Hex, Hex, Hex] };
    log.topics[topic] = zeroHash;
    assert.throws(
      () => parseBridgeReceipt({ status: "success", logs: [log] }, outbox),
      /source event/,
    );
  }
  assert.throws(() => parseBridgeReceipt({ status: "reverted", logs }, outbox), /reverted/);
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
