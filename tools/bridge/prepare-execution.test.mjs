import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { json } from "node:stream/consumers";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import {
  concatHex,
  decodeFunctionData,
  encodeAbiParameters,
  encodeEventTopics,
  hexToBytes,
  keccak256,
  parseAbiParameters,
  toHex,
  zeroHash,
} from "viem";
import { bridgeLeaf, bridgeMessageID } from "@metisl2/sdk/bridge";
import { messageAppended } from "@metisl2/sdk/wallet";

const read = (path) => JSON.parse(readFileSync(new URL(path, import.meta.url)));
const generic = read("../../spec/testvectors/bridge/generic.json");
const assets = read("../../spec/testvectors/bridge/asset.json");
const cli = fileURLToPath(new URL("prepare-execution.mjs", import.meta.url));
const word = (n) => toHex(n, { size: 32 });

test("execution CLI checks the selected event and directional fees even under a matching cached root", async (t) => {
  const work = mkdtempSync(join(tmpdir(), "bridge-execute-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  const file = join(work, "route.json");
  const hub = toHex(11, { size: 20 }),
    dispatcher = toHex(12, { size: 20 });
  let root, log;
  const server = createServer(async (req, res) => {
    const { id, method, params } = await json(req);
    let result;
    if (method === "eth_getBlockByHash")
      result = { number: "0x0", hash: params[0], transactions: [] };
    else if (method === "eth_getLogs") result = [{ address: params[0].address, ...log }];
    else if (method === "eth_call") {
      result = params[1].blockHash
        ? concatHex([root, word(1), word(300)])
        : concatHex([word(1), zeroHash]);
    } else assert.fail(method);
    res.end(JSON.stringify({ jsonrpc: "2.0", id, result }));
  });
  await new Promise((ready) => server.listen(0, "127.0.0.1", ready));
  t.after(() => server[Symbol.asyncDispose]());
  const rpc = "http://127.0.0.1:" + server.address().port;

  async function prepare(vector, { flip, messageID, emitter, sourceDomain, originalRoot } = {}) {
    const { descriptor, sourceDomain: domain } = vector;
    const direction = descriptor.direction ? "m2e" : "e2m";
    const instance = { domain, id: descriptor.outboxInstanceId, bridgeVersion: 1 };
    writeFileSync(
      file,
      JSON.stringify({
        l1Hub: hub,
        l1Dispatcher: dispatcher,
        l1RPC: rpc,
        l2RPC: rpc,
        l1HubFromBlock: 0,
        outboxInstances: { [direction]: instance },
      }),
    );
    // Position the vector at nonce zero, then change a single ABI word.
    const bytes = hexToBytes(vector.canonical);
    bytes.fill(0, 64, 96);
    const words = { domain: 1, nonce: 2, version: 5, amount: 6, length: 7, units: 8 };
    if (flip) bytes[words[flip] * 32 + 31] ^= 1;
    const envelope = toHex(bytes);
    log = {
      ...(emitter && { address: emitter }),
      topics: encodeEventTopics({
        abi: [messageAppended],
        args: {
          messageID: messageID ?? bridgeMessageID(envelope),
          sourceDomain: sourceDomain ?? domain,
          sourceNonce: 0n,
        },
      }),
      data: encodeAbiParameters(parseAbiParameters("bytes"), [envelope]),
    };
    root = bridgeLeaf(envelope);
    let empty = zeroHash;
    for (let level = 0; level < 32; level++) {
      root = keccak256(concatHex([root, empty]));
      empty = keccak256(concatHex([empty, empty]));
    }
    if (originalRoot) root = originalRoot;
    const { stdout } = await promisify(execFile)(process.execPath, [
      cli,
      file,
      direction,
      "0",
      "cached",
      word(42),
    ]);
    const name = descriptor.direction ? "L1BridgeDispatcher" : "L2BridgeDispatcher";
    const { abi } = read("../../contracts/out/" + name + ".sol/" + name + ".json");
    const call = decodeFunctionData({ abi, data: JSON.parse(stdout).data });
    assert.equal(call.functionName, "execute");
    assert.equal(call.args[2], envelope);
    return root;
  }

  await prepare(generic[0]);
  await prepare(generic[1]);
  const originalRoot = await prepare(assets[0]);
  for (const flip of ["version", "amount", "units"]) {
    await assert.rejects(prepare(assets[0], { flip, originalRoot }), /invalid message proof/);
  }
  await prepare(assets[0], { flip: "units" }); // An authenticated historical asset weight may differ.
  await prepare(assets[1]);
  await assert.rejects(prepare(generic[0], { flip: "units" }), /invalid Generic fee units/);
  await assert.rejects(prepare(generic[0], { flip: "length" }), /invalid bridge fee basis/);
  await assert.rejects(prepare(generic[1], { flip: "units" }), /invalid bridge fee basis/);
  await assert.rejects(prepare(assets[1], { flip: "length" }), /invalid bridge fee basis/);
  await assert.rejects(prepare(generic[0], { flip: "domain" }), /Source domain differs/);
  await assert.rejects(prepare(generic[0], { flip: "nonce" }), /source event differs/);
  await assert.rejects(prepare(generic[0], { messageID: zeroHash }), /source event differs/);
  // The event topic filter excludes a log from another domain before decoding.
  await assert.rejects(prepare(generic[0], { sourceDomain: zeroHash }), /incomplete source epoch/);
  await assert.rejects(prepare(generic[0], { emitter: dispatcher }), /unexpected source Outbox/);
});
