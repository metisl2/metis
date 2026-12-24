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
  toFunctionSelector,
  parseAbiParameters,
  toHex,
  zeroHash,
} from "viem";
import { bridgeMessageID, envelopeType } from "@metisl2/sdk/bridge";
import { messageAppended } from "@metisl2/sdk/wallet";

const read = (path) => JSON.parse(readFileSync(new URL(path, import.meta.url)));
const generic = read("../../spec/testvectors/bridge/generic.json");
const assets = read("../../spec/testvectors/bridge/asset.json");
const cli = fileURLToPath(new URL("prepare-execution.mjs", import.meta.url));
const word = (n) => toHex(n, { size: 32 });

test("execution CLI verifies source events and original bytes even under a matching cached root", async (t) => {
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
    else if (method === "eth_getBlockByNumber")
      result = { number: "0x0", hash: word(77), transactions: [] };
    else if (method === "eth_call") {
      if (params[0].data === toFunctionSelector("checkpoint()"))
        result = concatHex([root, word(1), word(300)]);
      else if (params[0].data.startsWith(toFunctionSelector("authenticatedRoots(uint64,bytes32)")))
        result = word(1);
      else result = "0x";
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
        epochCapacity: 300,
        outboxInstances: { [direction]: instance },
      }),
    );
    const payloadRaw = hexToBytes(vector.payload);
    if (flip === "amount") payloadRaw[63] ^= 1;
    const payload = toHex(payloadRaw);
    const sender = vector.message.sourceSender;
    const envelope = encodeAbiParameters(envelopeType, [sender, vector.messageType, payload]);
    const id = bridgeMessageID(sourceDomain ?? domain, 0n, envelope);
    log = {
      ...(emitter && { address: emitter }),
      topics: encodeEventTopics({
        abi: [messageAppended],
        args: {
          messageID: messageID ?? id,
          nonce: flip === "nonce" ? 1n : 0n,
          sourceSender: sender,
        },
      }),
      data: encodeAbiParameters(parseAbiParameters("uint8,bytes,uint64,uint256"), [
        vector.messageType,
        payload,
        flip === "version" ? 0n : 1n,
        flip === "price" ? 20n : 10n,
      ]),
    };
    root = originalRoot ?? id;

    const { stdout } = await promisify(execFile)(process.execPath, [
      cli,
      file,
      direction,
      "0",
      "cached",
      word(42),
    ]);
    const { contracts } = await import("@metisl2/sdk/static-execution");
    const call = decodeFunctionData({ abi: contracts, data: JSON.parse(stdout).data });
    assert.equal(call.functionName, "executeMessages");
    const [[range], gasFloor, requireAll] = call.args;
    assert.equal(range.messages[0].payload, payload);
    assert.equal(range.rootProof, "0x");
    assert.equal(range.rootCount, 1n);
    assert.equal(gasFloor, 0n);
    assert.equal(requireAll, false);
    assert.deepEqual(range.auxiliaryHashes, []);
    return root;
  }
  for (const vector of [...generic, ...assets]) await prepare(vector);
  const originalRoot = await prepare(assets[0]);
  assert.equal(await prepare(assets[0], { flip: "price" }), originalRoot);
  await assert.rejects(prepare(assets[0], { flip: "amount", originalRoot }), /do not open/);
  await assert.rejects(prepare(generic[0], { flip: "version" }), /source event/);
  await assert.rejects(prepare(generic[0], { flip: "nonce" }), /incomplete/);
  await assert.rejects(prepare(generic[0], { messageID: zeroHash }), /source event/);
  await assert.rejects(prepare(generic[0], { sourceDomain: zeroHash }), /source event/);
  await assert.rejects(prepare(generic[0], { emitter: dispatcher }), /inconsistent source/);
});
