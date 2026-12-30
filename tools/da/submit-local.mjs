import assert from "node:assert/strict";
import childProcess from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { deployer, prover } from "../bridge/accounts.mjs";

// Wait for one descendant of the pin. The partition fixture must work before finality.
const pinConfirmations = 2;

// Use local Geth IPC to trace the original execution. A later pin in the same
// block can make an eth_call against the end of that block succeed.
function traceRevert(work, { blockHash, transactionIndex, transactionHash }) {
  const project = readFileSync(join(work, "compose-project"), "utf8").trim();
  const compose = ["compose", "-p", project, "-f", "tools/l1/compose.yaml", "exec", "-T", "el0"];
  const script = `console.log(JSON.stringify(debug.traceBlockByHash(${JSON.stringify(blockHash)},
    {tracer:"callTracer",tracerConfig:{onlyTopCall:true}})[${transactionIndex}]))`;
  const output = childProcess.execFileSync(
    "docker",
    [...compose, "geth", "attach", "--exec", script, "/geth/geth.ipc"],
    { encoding: "utf8", timeout: 15_000, stdio: "pipe" },
  );
  // Geth prints the return value of console.log (null) on a separate line.
  const trace = JSON.parse(output.split("\n", 1)[0]);
  assert.equal(trace.txHash, transactionHash);
  if (trace.error) throw Error(trace.error);
  return { executionError: trace.result.error, revertData: trace.result.output ?? "0x" };
}

function checkReceiptIdentity(receipt, hash, account) {
  assert.equal(receipt.transactionHash, hash);
  assert.equal(
    receipt.from.toLowerCase(),
    account.address.toLowerCase(),
    "local settlement signer changed",
  );
  assert.ok(receipt.blockHash, "local settlement receipt missing block hash");
}

export async function readLocalAcceptance(reader, { transactionHash, blockHash }) {
  assert.ok(transactionHash, "RangeAccepted event missing transaction hash");
  assert.ok(blockHash, "RangeAccepted event missing block hash");
  const receipt = await reader.getTransactionReceipt({ hash: transactionHash });
  checkReceiptIdentity(receipt, transactionHash, prover);
  assert.equal(receipt.blockHash, blockHash, "RangeAccepted event and receipt block mismatch");
  assert.equal(receipt.status, "success");
  return receipt;
}

export async function submitLocalRange({
  work,
  reader,
  wallet,
  fixture,
  pinArgs,
  settlement,
  acceptArgs,
}) {
  const transactions = {};
  async function send(contract, account, functionName, args, confirmations = 1) {
    const hash = await wallet.writeContract({ ...contract, account, functionName, args });
    const tx = { transactionHash: hash };
    transactions[functionName] = tx;
    const receipt = await reader.waitForTransactionReceipt({
      hash,
      confirmations,
      checkReplacement: false,
      pollingInterval: 500,
      timeout: 120_000,
    });
    checkReceiptIdentity(receipt, hash, account);
    tx.blockHash = receipt.blockHash;
    if (receipt.status === "reverted") {
      tx.gasUsed = String(receipt.gasUsed);
      try {
        Object.assign(tx, traceRevert(work, receipt));
      } catch (error) {
        tx.traceError = error.message;
      }
      throw Error(`${functionName} reverted`);
    }
    assert.equal(receipt.status, "success");
    return receipt;
  }

  try {
    const pin = await send(fixture, deployer, "pin", pinArgs, pinConfirmations);
    // The two accounts have independent nonces. Require the exact pair on the
    // canonical pin block before letting the Prover sign.
    const pinned = await reader.readContract({
      ...fixture,
      functionName: "verify",
      args: pinArgs,
      blockHash: pin.blockHash,
      requireCanonical: true,
    });
    assert.equal(pinned, true, "development proof is not pinned");
    const receipt = await send(settlement, prover, "acceptRange", acceptArgs);
    console.info("Local settlement included", JSON.stringify(transactions));
    return receipt;
  } catch (cause) {
    throw Error(`Local settlement failed ${JSON.stringify(transactions)}`, { cause });
  }
}
