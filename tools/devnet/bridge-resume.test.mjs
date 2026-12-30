// An activation receipt and a wallet's finalized storage opening remain usable after the chain advances.
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { existsSync, mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { json } from "node:stream/consumers";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { isDeepStrictEqual, promisify } from "node:util";
import {
  encodeFunctionData,
  encodeEventTopics,
  encodeFunctionResult,
  parseAbi,
  parseTransaction,
  toHex,
  zeroHash,
} from "viem";
import { deployer, devnetOwner, prover } from "../bridge/accounts.mjs";
import { createBridgeSite } from "./bridge-site.mjs";

async function listen(t, server) {
  await new Promise((ready) => server.listen(0, "127.0.0.1", ready));
  t.after(() => server[Symbol.asyncDispose]());
  return "http://127.0.0.1:" + server.address().port;
}

test("stop retired Bridge workers on startup and remaining workers on shutdown", async (t) => {
  const work = mkdtempSync(join(tmpdir(), "bridge-workers-"));
  const cwd = fileURLToPath(new URL("../..", import.meta.url));
  const invoke = promisify(execFile);
  const worker = (action, ...args) =>
    invoke(process.execPath, ["tools/devnet/bridge-process.mjs", action, work, ...args], { cwd });
  const names = ["retired-capture", "retired-delivery", "site"];
  t.after(async () => {
    try {
      for (const name of names) await worker("stop", name);
    } finally {
      rmSync(work, { recursive: true, force: true });
    }
  });
  const generator = join(work, "ethgen");
  writeFileSync(generator, "#!/bin/sh\nexit 42\n", { mode: 0o700 });
  writeFileSync(join(work, "docker"), "#!/bin/sh\nexit 0\n", { mode: 0o700 });
  for (const name of names.slice(0, 2)) await worker("start", name, "sleep", "60");
  await worker("start", "site", "node", "-e", "setTimeout(() => {}, 60000)");
  const site = JSON.parse(readFileSync(join(work, "site.process.json")));
  const bridge = (action) =>
    invoke("bash", ["tools/devnet/bridge.sh", action], {
      cwd,
      env: {
        ...process.env,
        METIS_BRIDGE_WORK: work,
        ETHGEN: generator,
        PATH: work + ":" + process.env.PATH,
      },
    });
  await assert.rejects(bridge("up"), { code: 42 });
  for (const name of names.slice(0, 2)) {
    assert.equal((await worker("status", name)).stdout.trim(), "stopped");
  }
  assert.equal((await worker("status", "site")).stdout.trim(), "running");
  await bridge("down");
  assert.equal((await worker("status", "site")).stdout.trim(), "stopped");
  assert.throws(() => process.kill(site.pid, 0), { code: "ESRCH" });
  // A saved restart point must not make status wait for the stopped L1.
  writeFileSync(
    join(work, "beacon-resume.json"),
    JSON.stringify({
      envelope: {
        signed_execution_payload_envelope: { message: { payload: { block_number: "42" } } },
      },
    }),
  );
  writeFileSync(join(work, "bridge.json"), "{}");
  mkdirSync(join(work, "sequencer-a"));
  writeFileSync(join(work, "sequencer-a/network.json"), JSON.stringify({ AdminPort: 9999 }));
  writeFileSync(join(work, "curl"), "#!/bin/sh\nexit 1\n", { mode: 0o700 });
  assert.equal((await bridge("status")).stdout.trim(), "Metis node stopped");
});

test("validate both persistent bridge owners before funding the planned address", async (t) => {
  const work = mkdtempSync(join(tmpdir(), "bridge-funding-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  const requests = [];
  const el0 = await listen(
    t,
    createServer(async (req, res) => {
      const { id, method, params } = await json(req);
      requests.push([method, params[0]]);
      // Stop at the balance query, before sending funds or starting members.
      res.end(
        JSON.stringify({ jsonrpc: "2.0", id, error: { code: -32602, message: "balance probe" } }),
      );
    }),
  );
  for (const dir of ["source", "bridge-deployment"]) mkdirSync(join(work, dir));
  for (const [name, value] of Object.entries({
    "bridge.json": {},
    "route.json": {},
    "source/manifest.json": { GenericBridge: { L1ChainID: 754157 } },
    "source/commitments.json": {},
    "sources.json": { el0 },
  }))
    writeFileSync(join(work, name), JSON.stringify(value));
  const init = (outboxOwner, dispatcherOwner) => {
    writeFileSync(
      join(work, "bridge-deployment/plan.json"),
      JSON.stringify({ config: { outboxOwner, dispatcherOwner } }),
    );
    return promisify(execFile)(
      process.execPath,
      ["tools/devnet/bridge-network.mjs", work, "init"],
      {
        cwd: fileURLToPath(new URL("../..", import.meta.url)),
      },
    );
  };
  const owner = devnetOwner.address.toLowerCase();
  await assert.rejects(init(deployer.address, deployer.address), /unexpected devnet Hub owner/);
  await assert.rejects(init(owner, deployer.address), /unexpected devnet Dispatcher owner/);
  assert.deepEqual(requests, []);
  await assert.rejects(init(owner, owner), /balance probe/);
  assert.deepEqual(requests, [["eth_getBalance", devnetOwner.address]]);
});

test("wait for both Sequencers to apply the target through a transient RPC failure", async (t) => {
  const work = mkdtempSync(join(tmpdir(), "bridge-origins-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  let referenceAttempts = 0;
  const primary = await listen(
    t,
    createServer(async (req, res) => {
      const { id, method } = await json(req);
      assert.equal(method, "metis_getAppliedOrigin");
      res.end(JSON.stringify({ jsonrpc: "2.0", id, result: { BlockNumber: "0x5" } }));
    }),
  );
  const reference = await listen(
    t,
    createServer(async (req, res) => {
      const { id, method } = await json(req);
      assert.equal(method, "metis_getAppliedOrigin");
      switch (++referenceAttempts) {
        case 1:
          return res.destroy();
        case 2:
          return res.end(JSON.stringify({ jsonrpc: "2.0", id, result: { BlockNumber: "0x4" } }));
        default:
          return res.end(JSON.stringify({ jsonrpc: "2.0", id, result: { BlockNumber: "0x5" } }));
      }
    }),
  );
  for (const dir of ["source", "sequencer-a", "sequencer-b"]) mkdirSync(join(work, dir));
  for (const [name, value] of Object.entries({
    "bridge.json": {},
    "route.json": {},
    "source/manifest.json": { GenericBridge: { L1ChainID: 1 } },
    "source/commitments.json": {},
    "sources.json": { el0: primary },
    "sequencer-a/network.json": { RPC: { HTTPPort: Number(new URL(primary).port) } },
    "sequencer-b/network.json": { RPC: { HTTPPort: Number(new URL(reference).port) } },
  }))
    writeFileSync(join(work, name), JSON.stringify(value));
  await promisify(execFile)(
    process.execPath,
    ["tools/devnet/bridge-network.mjs", work, "wait-origin", "5"],
    { cwd: fileURLToPath(new URL("../..", import.meta.url)), timeout: 10_000 },
  );
  assert.equal(referenceAttempts, 3);
});

test("serve the historical opening and static proofs from their configured sources", async (t) => {
  const work = mkdtempSync(join(tmpdir(), "bridge-rpc-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  const request = {
    jsonrpc: "2.0",
    id: 1,
    method: "eth_getProof",
    params: [
      toHex(2, { size: 20 }),
      [],
      { blockHash: toHex(3, { size: 32 }), requireCanonical: true },
    ],
  };
  const response = { jsonrpc: "2.0", id: 1, result: { accountProof: ["0x1234"] } };
  const archive = await listen(
    t,
    createServer(async (req, res) => {
      if (req.method === "GET") {
        if (req.url === "/proof-bucket/v1/trees/latest.json")
          res.end(JSON.stringify({ count: 17 }));
        else res.writeHead(404).end();
        return;
      }
      const query = await json(req);
      if (req.url === "/archive" && isDeepStrictEqual(query, request)) {
        res.end(JSON.stringify(response));
      } else res.writeHead(404).end();
    }),
  );
  writeFileSync(
    join(work, "sources.json"),
    JSON.stringify({ el0: archive + "/pruned", el1: archive + "/archive" }),
  );
  mkdirSync(join(work, "sequencer-a"));
  writeFileSync(join(work, "sequencer-a/network.json"), JSON.stringify({ RPC: { HTTPPort: 1 } }));
  writeFileSync(
    join(work, "store.json"),
    JSON.stringify({ Endpoint: archive, Bucket: "proof-bucket" }),
  );
  const site = await listen(t, createBridgeSite(work));
  const result = await fetch(site + "/rpc/l1", { method: "POST", body: JSON.stringify(request) });
  assert.equal(result.status, 200);
  assert.deepEqual(await result.json(), response);
  const published = await fetch(site + "/proofs/v1/trees/latest.json");
  assert.equal(published.status, 200);
  assert.deepEqual(await published.json(), { count: 17 });
});

test("confirm activation on both ELs and recover the exact receipt without resubmitting", async (t) => {
  const work = mkdtempSync(join(tmpdir(), "bridge-activation-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  const domain = toHex(1, { size: 32 }),
    acceptedID = toHex(2, { size: 32 }),
    transaction = toHex(3, { size: 32 }),
    block = toHex(4, { size: 32 });
  let signer = devnetOwner.address;
  const receiver = toHex(5, { size: 20 });
  const settlement = toHex(7, { size: 20 });
  const input = encodeFunctionData({
    abi: parseAbi(["function prepareGenericReceiving(uint64,bytes32)"]),
    functionName: "prepareGenericReceiving",
    args: [24n, acceptedID],
  });
  const anchor = [0n, zeroHash, zeroHash, 0n, zeroHash, zeroHash, [false, zeroHash, zeroHash, 0n]];
  const stored = encodeFunctionResult({
    abi: JSON.parse(
      readFileSync(
        new URL("../../contracts/out/L1Settlement.sol/L1Settlement.json", import.meta.url),
      ),
    ).abi,
    functionName: "readAcceptedRecord",
    result: [[zeroHash, zeroHash, anchor], acceptedID],
  });
  let submitted = false;
  const topics = encodeEventTopics({
    abi: parseAbi(["event GenericPrepared(bytes32 indexed domain)"]),
    eventName: "GenericPrepared",
    args: { domain },
  });
  const methods = [];
  const receipts = [];
  const fork = toHex(6, { size: 32 });
  const blocks = { "/el0": block, "/el1": fork };
  const eth = await listen(
    t,
    createServer(async (req, res) => {
      const { method, id, params } = await json(req);
      const reply = (result) => res.end(JSON.stringify({ jsonrpc: "2.0", id, result }));
      if (method === "eth_getTransactionReceipt") {
        assert.deepEqual(params, [transaction]);
        receipts.push(req.url);
        return reply({
          transactionHash: transaction,
          blockHash: blocks[req.url],
          blockNumber: "0x10",
          status: "0x1",
          logs: [],
        });
      }
      assert.equal(req.url, "/el0");
      methods.push(method);
      if (method === "eth_call")
        return reply(params[0].to === settlement ? stored : toHex(Number(submitted), { size: 32 }));
      if (method === "eth_fillTransaction")
        return reply({
          tx: {
            ...params[0],
            input: params[0].data,
            type: "0x2",
            nonce: "0x0",
            gas: "0x100000",
            maxFeePerGas: "0x2",
            maxPriorityFeePerGas: "0x1",
          },
        });
      if (method === "eth_sendRawTransaction") {
        assert(!submitted, "activation was already mined");
        const tx = parseTransaction(params[0]);
        assert.equal(tx.to, receiver);
        assert.equal(tx.data, input);
        submitted = true;
        return reply(transaction);
      }
      if (method === "eth_getTransactionByHash")
        return reply({ hash: transaction, blockHash: block, from: signer, to: receiver, input });
      if (
        method === "eth_getLogs" &&
        params[0].address === receiver &&
        isDeepStrictEqual(params[0].topics, topics)
      )
        return reply([
          {
            address: receiver,
            topics,
            data: "0x",
            blockHash: block,
            transactionHash: transaction,
            logIndex: "0x0",
            blockNumber: "0x10",
            transactionIndex: "0x0",
            removed: false,
          },
        ]);
      return reply([]);
    }),
  );
  const sources = { el0: eth + "/el0", el1: eth + "/el1" };
  mkdirSync(join(work, "bridge-deployment"));
  for (const [name, value] of Object.entries({
    "bridge-deployment/plan.json": { config: { dispatcherOwner: devnetOwner.address } },
    "bridge.json": {
      l1Dispatcher: receiver,
      settlement,
      l1HubFromBlock: "7",
      outboxInstances: { m2e: { domain, bridgeVersion: 1 } },
    },
    "asset-bootstrap.accepted.json": { height: 24, acceptedID },
    "sources.json": sources,
  }))
    writeFileSync(join(work, name), JSON.stringify(value));
  const resume = () =>
    promisify(execFile)(
      process.execPath,
      ["tools/bridge/enable-l1-receive.mjs", work, "asset-bootstrap"],
      { cwd: fileURLToPath(new URL("../..", import.meta.url)), timeout: 10000 },
    );
  const activation = join(work, "l1-receive.json");
  const initial = ["/el0", "/el1"];
  const refreshed = ["/el0", "/el0", "/el1", "/el1"];
  const rejected = async (reason, expected) => {
    await assert.rejects(resume(), reason);
    assert(!existsSync(activation));
    assert.deepEqual(receipts.splice(0).sort(), expected);
  };
  await rejected(/disagree on inclusion/, initial);
  assert(submitted);
  methods.length = 0;
  await rejected(/disagree on inclusion/, initial);
  blocks["/el0"] = fork;
  await rejected(/activation event block/, refreshed);
  assert.deepEqual(methods.splice(0), ["eth_call", "eth_getLogs", "eth_call", "eth_getLogs"]);
  blocks["/el0"] = blocks["/el1"] = block;
  await resume();
  assert.deepEqual(receipts.sort(), refreshed);
  assert.deepEqual(JSON.parse(readFileSync(activation)), {
    height: 24,
    acceptedID,
    domain,
    transaction,
    block,
  });
  assert.deepEqual(methods, ["eth_call", "eth_getLogs", "eth_getTransactionByHash"]);
  for (const el1 of [undefined, sources.el0]) {
    writeFileSync(join(work, "sources.json"), JSON.stringify({ ...sources, el1 }));
    await assert.rejects(resume(), /independent el1/);
  }
  writeFileSync(join(work, "sources.json"), JSON.stringify(sources));
  signer = deployer.address;
  await assert.rejects(resume(), /activation signer changed/);
  const changeOwner = (owner) =>
    writeFileSync(
      join(work, "bridge-deployment/plan.json"),
      JSON.stringify({ config: { dispatcherOwner: owner.address } }),
    );
  changeOwner(prover);
  await assert.rejects(resume(), /unknown local bridge owner/);
  changeOwner(deployer);
  await resume();
  changeOwner(devnetOwner);
  signer = devnetOwner.address;
  writeFileSync(
    join(work, "asset-bootstrap.accepted.json"),
    JSON.stringify({ height: 25, acceptedID }),
  );
  await assert.rejects(resume(), /activation receipt is for another Accepted record/);
});

test("resume a settlement with accepted parts after interruption before finality inputs", async (t) => {
  const work = mkdtempSync(join(tmpdir(), "bridge-round-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  mkdirSync(join(work, "sequencer-a"));
  writeFileSync(join(work, "sequencer-a/network.json"), JSON.stringify({ RPC: { HTTPPort: 1 } }));
  const pending = { height: 7, execution: 7, count: 1, publish: true, refund: false };
  const accepted = { height: 7, slot: "12", acceptedID: toHex(2, { size: 32 }) };
  const inputs = { Post: { E: 7 } };
  for (const [name, value] of Object.entries({
    "pending-settlement": pending,
    "user-7.accepted": accepted,
    "user-7-part-0.accepted": accepted,
    "user-7-part-0.inputs": inputs,
  }))
    writeFileSync(join(work, name + ".json"), JSON.stringify(value));

  // The replay and Ethereum submissions already succeeded. Reject any second acceptance attempt.
  writeFileSync(
    join(work, "metis-node"),
    '#!/bin/sh\ntest "$1" = replay && test "$2" = signed && test "$3" = --resume\n',
    {
      mode: 0o700,
    },
  );
  writeFileSync(
    join(work, "node"),
    `#!/bin/sh
case "$1" in
  */bridge-network.mjs) test "$3" = export ;;
  */accepted-evidence.mjs) cmp "$2/$4.inputs.json" "$2/$4-part-0.inputs.json" ;;
  */register-checkpoint.mjs) exit 0 ;;
  *) exit 1 ;;
esac
`,
    { mode: 0o700 },
  );
  await promisify(execFile)("bash", ["tools/devnet/bridge-maintain.sh", work, "publish"], {
    cwd: fileURLToPath(new URL("../..", import.meta.url)),
    env: { ...process.env, BRIDGE_SINGLE_ROUND: "1", PATH: work + ":" + process.env.PATH },
  });
  assert.deepEqual(JSON.parse(readFileSync(join(work, "user-7.inputs.json"))), inputs);
  assert.deepEqual(JSON.parse(readFileSync(join(work, "last-settlement.json"))), pending);
});

test("retry worker initialization after a failed tx init, then preserve the journal", async (t) => {
  const work = mkdtempSync(join(tmpdir(), "bridge-init-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  const rpc = await listen(
    t,
    createServer(async (req, res) => {
      const { id, method } = await json(req);
      const result = {
        eth_getTransactionCount: "0x7",
        eth_getCode: "0x01",
        metis_estimateTransactionFees: { protocolVersion: "0x1" },
      }[method];
      assert.ok(result, method);
      res.end(JSON.stringify({ jsonrpc: "2.0", id, result }));
    }),
  );
  for (const dir of ["source", "sequencer-a"]) mkdirSync(join(work, dir));
  for (const [name, value] of Object.entries({
    "bridge.json": {},
    "route.json": {},
    "source/manifest.json": {
      ChainID: 10,
      GenericBridge: {
        L1ChainID: 1,
        L1BridgeVersion: 1,
        EpochCapacity: 4,
        L1OutboxInstanceID: toHex(5, { size: 32 }),
      },
    },
    "source/commitments.json": {},
    "sources.json": { el0: rpc },
    "store.json": { Region: "us-east-1", Bucket: "metis-bridge", Endpoint: rpc },
    "sequencer-a/network.json": { RPC: { HTTPPort: Number(new URL(rpc).port) } },
  }))
    writeFileSync(join(work, name), JSON.stringify(value));
  const attempts = join(work, "attempts");
  writeFileSync(
    join(work, "metis-executor"),
    `#!/bin/sh
[ "$1 $2 $3" = "tx init --config" ] && test -s "$4" || exit 2
echo init >> "${attempts}"
test "$(wc -l < "${attempts}")" -eq 2
`,
    { mode: 0o700 },
  );
  const run = () =>
    promisify(execFile)(process.execPath, ["tools/devnet/bridge-network.mjs", work, "executor"], {
      cwd: fileURLToPath(new URL("../..", import.meta.url)),
    });
  await assert.rejects(run());
  await run();
  await run();
  assert.equal(readFileSync(attempts, "utf8"), "init\ninit\n");
  const config = JSON.parse(readFileSync(join(work, "worker.json")));
  const { Proof } = JSON.parse(readFileSync(join(work, "executor.json")));
  assert.deepEqual(Proof.Store, { Region: "us-east-1", Bucket: "metis-bridge", Endpoint: rpc });
  assert.equal(config.Domain.FirstNonce, 7);
  assert.equal(config.ProtocolVersion, 1);
  assert.equal(config.Source.BridgeVersion, 1);
  assert.equal(config.EpochCapacity, 4);
  assert.equal(config.Source.OutboxInstanceId, toHex(5, { size: 32 }));
});

test("reuse complete publication wallets after interruption before the settlement plan", async (t) => {
  const work = mkdtempSync(join(tmpdir(), "settlement-init-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  const el0 = await listen(
    t,
    createServer(async (req, res) => {
      const { id, method } = await json(req);
      const result = {
        eth_getBlockByNumber: { hash: toHex(12, { size: 32 }), transactions: [] },
        eth_getTransactionCount: "0x0",
      }[method];
      assert.ok(result, method);
      res.end(JSON.stringify({ jsonrpc: "2.0", id, result }));
    }),
  );
  mkdirSync(join(work, "source"));
  writeFileSync(join(work, "sources.json"), JSON.stringify({ el0 }));
  writeFileSync(join(work, "source/manifest.json"), "{}");
  writeFileSync(join(work, "source/authority.json"), "{}");
  // Interrupt the second key generation, then stop just before the dry run.
  writeFileSync(
    join(work, "go"),
    `#!/bin/sh
set -eu
while [ "$1" != --key-file ]; do shift; done
case "$2" in
  */relay.keys.*/*) if [ ! -e "$WORK/retry" ]; then echo interrupted >&2; exit 1; fi ;;
esac
echo key > "$2"
echo '{"Address":"0x0000000000000000000000000000000000000001"}'
`,
    { mode: 0o700 },
  );
  const deploy = () =>
    promisify(execFile)(process.execPath, ["tools/da/deploy-local.mjs", work], {
      cwd: fileURLToPath(new URL("../..", import.meta.url)),
      env: { ...process.env, WORK: work, PATH: work + ":" + process.env.PATH },
    });
  await assert.rejects(deploy(), /interrupted/);
  const password = readFileSync(join(work, "publisher.keys/password"));
  writeFileSync(join(work, "retry"), "");
  await assert.rejects(deploy(), /ENOENT.*commitments.json/);
  writeFileSync(join(work, "go"), "#!/bin/sh\nexit 1\n");
  await assert.rejects(deploy(), /ENOENT.*commitments.json/);
  assert.deepEqual(readFileSync(join(work, "publisher.keys/password")), password);
  rmSync(join(work, "relay.keys/password"));
  await assert.rejects(deploy(), /missing local relay key material/);
});
