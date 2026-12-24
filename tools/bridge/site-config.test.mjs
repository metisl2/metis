import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { json } from "node:stream/consumers";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { concatHex, toHex } from "viem";

const root = fileURLToPath(new URL("../../", import.meta.url));
const word = (n) => toHex(n, { size: 32 });
const address = (n) => toHex(n, { size: 20 });

test("site config checks both original contracts at nonzero Metis genesis", async (t) => {
  const work = mkdtempSync(join(tmpdir(), "bridge-site-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  mkdirSync(join(work, "source"));
  const save = (path, data) => writeFileSync(join(work, path), JSON.stringify(data));
  const manifest = JSON.parse(
    readFileSync(join(root, "spec/testvectors/migration/network/manifest.json")),
  );
  const bridge = manifest.GenericBridge;
  manifest.Migration.PreservedTokens = [7, 8].map((n) => ({
    L1Token: address(5),
    L2Asset: address(n),
  }));
  save("source/manifest.json", manifest);
  save("source/commitments.json", { ExecutionBlockHash: word(41) });
  save("route.json", { genesisHash: word(1) });
  save("bridge.json", { l1Registry: bridge.Registry.Account, outboxInstances: {} });
  const assets = [7, 8].map((n) => ({ mappingCommitment: word(n), symbol: "OLD" }));
  save("asset-legacy-routes.json", assets);

  let mask = 3,
    second = 8;
  const server = createServer(async (req, res) => {
    const { id, method, params } = await json(req);
    const l2 = req.url === "/metis";
    let result;
    if (method === "eth_chainId") result = toHex(l2 ? manifest.ChainID : bridge.L1ChainID);
    else if (method === "eth_getBlockByNumber") {
      assert.equal(params[0], l2 && manifest.Migration ? "0x29" : "0x0");
      result = { number: params[0], hash: word(l2 ? 41 : 1), transactions: [] };
    } else {
      assert.equal(method, "eth_call");
      const first = params[0].data.endsWith(word(7).slice(2));
      result = concatHex(
        [5, first ? 7 : second, manifest.Migration ? 4 : 3, 6, first ? 1 : 2, mask].map(word),
      );
    }
    res.end(JSON.stringify({ jsonrpc: "2.0", id, result }));
  });
  await new Promise((ready) => server.listen(0, "127.0.0.1", ready));
  t.after(() => server[Symbol.asyncDispose]());
  const rpc = "http://127.0.0.1:" + server.address().port;
  const generate = (kind) =>
    promisify(execFile)(
      process.execPath,
      ["tools/bridge/site-config.mjs", work, rpc, rpc + "/metis", "/proofs", kind],
      { cwd: root },
    );
  const pair = JSON.parse((await generate("legacy")).stdout).pairs[0];
  assert.deepEqual(pair.assets, assets);
  assert.equal(pair.l2.genesisHeight, 41);
  assert.equal(pair.l2.fromBlock, 41);
  assert.equal(pair.l2.genesisHash, word(41));
  mask = 2;
  await assert.rejects(generate("legacy"), /unexpected mapping/);
  mask = 3;
  second = 9;
  await assert.rejects(generate("legacy"), /unexpected mapping/);

  delete manifest.Migration;
  delete manifest.ExecutionGenesisHeight;
  save("source/manifest.json", manifest);
  save("bridge.json", {
    l1Registry: bridge.Registry.Account,
    l1Token: address(5),
    outboxInstances: {},
  });
  save("asset-asset-routes.json", { token: address(7), commitments: [word(7)] });
  const fresh = JSON.parse((await generate("asset")).stdout).pairs[0];
  assert.deepEqual(fresh.assets, [{ mappingCommitment: word(7), symbol: "DUSD" }]);
  assert.equal(fresh.l2.genesisHeight, 0);
  assert.equal(fresh.l2.fromBlock, 0);
});
