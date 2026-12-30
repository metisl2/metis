import assert from "node:assert/strict";
import childProcess from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import {
  createPublicClient,
  custom,
  decodeFunctionData,
  encodeFunctionData,
  numberToHex,
} from "viem";
import { deployer, prover } from "../bridge/accounts.mjs";
import { readLocalAcceptance, submitLocalRange } from "./submit-local.mjs";

const word = (n) => numberToHex(n, { size: 32 });
const pinHash = word(1);
const acceptanceHash = word(2);
const read = (file) => JSON.parse(readFileSync(new URL("../../" + file, import.meta.url)));
const fixture = {
  address: numberToHex(3, { size: 20 }),
  abi: read("contracts/out/DevelopmentProofFixtures.sol/DevelopmentProofFixtures.json").abi,
};
const settlement = {
  address: numberToHex(4, { size: 20 }),
  abi: read("contracts/out/L1Settlement.sol/L1Settlement.json").abi,
};
const { publicValues, calldata } = read("spec/testvectors/da/accepted-range.json");
const { args: acceptArgs } = decodeFunctionData({ abi: settlement.abi, data: calldata });
const pinArgs = [publicValues, acceptArgs[2]];
const contracts = { fixture, pinArgs, settlement, acceptArgs };

function testWallet(record) {
  return {
    async writeContract({ address, abi, functionName, account, args }) {
      const pin = functionName === "pin";
      assert.equal(address, (pin ? fixture : settlement).address);
      assert.equal(account.address, (pin ? deployer : prover).address);
      const data = encodeFunctionData({ abi, functionName, args });
      assert.equal(
        data,
        pin ? encodeFunctionData({ ...fixture, functionName: "pin", args: pinArgs }) : calldata,
      );
      record(functionName);
      return pin ? pinHash : acceptanceHash;
    },
  };
}

test("an orphaned pin must be confirmed again before the separate Prover submits", async (t) => {
  let head = 10;
  const events = [];
  const reader = createPublicClient({
    transport: custom({
      async request({ method, params }) {
        if (method === "eth_blockNumber") return numberToHex(++head);
        if (method === "eth_getTransactionReceipt") {
          const [hash] = params;
          if (hash === pinHash) {
            // The block at 10 is lost. The same transaction returns in block 12.
            if (head === 11) return null;
            const height = head === 10 ? 10 : 12;
            return {
              transactionHash: hash,
              from: deployer.address,
              status: "0x1",
              blockNumber: numberToHex(height),
              blockHash: word(height),
            };
          }
          assert.equal(hash, acceptanceHash);
          return {
            transactionHash: hash,
            from: prover.address,
            status: head >= 12 ? "0x1" : "0x0",
            blockNumber: numberToHex(head + 1),
            blockHash: word(head + 1),
          };
        }
        if (method === "eth_call") {
          const [call, block] = params;
          assert.deepEqual(block, { blockHash: word(12), requireCanonical: true });
          assert.equal(call.to, fixture.address);
          assert.equal(
            call.data,
            encodeFunctionData({ ...fixture, functionName: "verify", args: pinArgs }),
          );
          events.push(["verify", head]);
          return word(1);
        }
        assert.fail(method);
      },
    }),
  });
  const wallet = testWallet((name) => events.push([name, head]));
  const log = t.mock.method(console, "info", () => {});
  const receipt = await submitLocalRange({ reader, wallet, ...contracts });
  assert.deepEqual(JSON.parse(log.mock.calls[0].arguments[1]), {
    pin: { transactionHash: pinHash, blockHash: word(12) },
    acceptRange: { transactionHash: acceptanceHash, blockHash: receipt.blockHash },
  });
  assert.equal(receipt.transactionHash, acceptanceHash);
  assert.deepEqual(events, [
    ["pin", 10],
    ["verify", 13],
    ["acceptRange", 13],
  ]);
});

function submission() {
  const writes = [];
  const pin = {
    from: deployer.address,
    transactionHash: pinHash,
    blockHash: word(10),
    status: "success",
  };
  const accepted = {
    from: prover.address,
    transactionHash: acceptanceHash,
    blockHash: word(12),
    status: "success",
  };
  const wallet = testWallet((name) => writes.push(name));
  const reader = {
    async waitForTransactionReceipt({ hash }) {
      return hash === pinHash ? pin : accepted;
    },
    async readContract() {
      return true;
    },
    async getTransactionReceipt({ hash }) {
      assert.equal(hash, acceptanceHash);
      return accepted;
    },
  };
  return { writes, reader, wallet, pin, accepted, ...contracts };
}

test("an orphaned block or missing proof stops the Prover before signing", async () => {
  for (const orphan of [true, false]) {
    const input = submission();
    input.reader.readContract = async () => {
      if (orphan) throw Error("hash is not currently canonical");
      return false;
    };
    await assert.rejects(submitLocalRange(input), ({ cause }) => {
      assert.match(
        cause.message,
        orphan ? /hash is not currently canonical/ : /development proof is not pinned/,
      );
      return true;
    });
    assert.deepEqual(input.writes, ["pin"]);
  }
});

test("local submissions require a block hash before reading the pin or acceptance", async () => {
  for (const step of ["pin", "accepted"]) {
    const input = submission();
    input[step].blockHash = null;
    await assert.rejects(submitLocalRange(input), ({ cause }) => {
      assert.match(cause.message, /missing block hash/);
      return true;
    });
    assert.deepEqual(input.writes, step === "pin" ? ["pin"] : ["pin", "acceptRange"]);
  }
});

test("an unrelated receipt cannot supply block or execution details for the pin", async () => {
  for (const mismatch of [{ transactionHash: acceptanceHash }, { from: prover.address }]) {
    const input = submission();
    Object.assign(input.pin, mismatch, { status: "reverted", gasUsed: 30000n });
    await assert.rejects(submitLocalRange(input), (error) => {
      assert.equal(error.cause.code, "ERR_ASSERTION");
      assert.ok(error.message.includes(pinHash));
      assert.doesNotMatch(error.message, /blockHash|gasUsed|traceError|revertData/);
      return true;
    });
    assert.deepEqual(input.writes, ["pin"]);
  }
});

test("report the reverted transaction's output from the Geth console", async (t) => {
  const work = mkdtempSync(join(tmpdir(), "local-settlement-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  writeFileSync(join(work, "compose-project"), "test-settlement\n");
  const input = submission();
  Object.assign(input.accepted, { status: "reverted", gasUsed: 82034n, transactionIndex: 1 });
  const trace = {
    txHash: acceptanceHash,
    result: { error: "execution reverted", output: "0x561ce9bb" },
  };
  const run = t.mock.method(childProcess, "execFileSync", () => JSON.stringify(trace) + "\nnull\n");
  await assert.rejects(submitLocalRange({ ...input, work }), (error) => {
    assert.equal(error.cause.message, "acceptRange reverted");
    assert.match(error.message, /"executionError":"execution reverted"/);
    assert.match(error.message, /"revertData":"0x561ce9bb"/);
    return true;
  });
  const [, args] = run.mock.calls[0].arguments;
  assert.ok(args.includes("test-settlement"));
  const script = args[args.indexOf("--exec") + 1];
  assert.ok(script.includes(input.accepted.blockHash));
  assert.ok(script.includes("[1]"));
  assert.ok(script.includes('tracer:"callTracer"'));

  trace.result = { error: "out of gas" };
  await assert.rejects(submitLocalRange({ ...input, work }), (error) => {
    assert.match(error.message, /"executionError":"out of gas"/);
    assert.match(error.message, /"revertData":"0x"/);
    return true;
  });

  trace.txHash = pinHash;
  await assert.rejects(submitLocalRange({ ...input, work }), (error) => {
    assert.match(error.message, /traceError/);
    assert.doesNotMatch(error.message, /executionError|revertData/);
    return true;
  });
});

test("a reverted acceptance keeps both receipt identities even without a Geth trace", async () => {
  const input = submission();
  input.accepted.status = "reverted";
  input.accepted.gasUsed = 82034n;
  await assert.rejects(submitLocalRange({ ...input, work: import.meta.dirname }), (error) => {
    assert.equal(error.cause.message, "acceptRange reverted");
    for (const hash of [pinHash, input.pin.blockHash, acceptanceHash, input.accepted.blockHash]) {
      assert.ok(error.message.includes(hash));
    }
    assert.match(error.message, /traceError/);
    assert.match(error.message, /82034/);
    return true;
  });
  assert.deepEqual(input.writes, ["pin", "acceptRange"]);
});

test("resume requires the recorded transaction and a successful Prover receipt", async () => {
  const { reader, accepted } = submission();
  const event = { transactionHash: acceptanceHash, blockHash: accepted.blockHash };
  assert.equal(await readLocalAcceptance(reader, event), accepted);
  await assert.rejects(
    readLocalAcceptance(reader, { transactionHash: null }),
    /missing transaction hash/,
  );
  await assert.rejects(
    readLocalAcceptance(reader, { ...event, blockHash: null }),
    /missing block hash/,
  );
  await assert.rejects(
    readLocalAcceptance(reader, { ...event, blockHash: word(13) }),
    /block mismatch/,
  );
  accepted.blockHash = null;
  await assert.rejects(readLocalAcceptance(reader, event), /missing block hash/);
  accepted.blockHash = event.blockHash;
  accepted.from = deployer.address;
  await assert.rejects(readLocalAcceptance(reader, event), /local settlement signer changed/);
  accepted.from = prover.address;
  accepted.status = "reverted";
  await assert.rejects(readLocalAcceptance(reader, event), /reverted/);
});
