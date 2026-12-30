import assert from "node:assert/strict";
import { waitForTransactionReceipt } from "viem/actions";

// The next estimate and nonce lookup use the submitting EL, which can lag
// behind the independent reader even for a transaction it submitted itself.
export async function confirmL1(wallet, reader, hash) {
  const options = { hash, checkReplacement: false, pollingInterval: 500, timeout: 180_000 };
  async function check(el, pending) {
    const receipt = await pending.catch((cause) => {
      throw new Error(`Failed to confirm ${hash} on ${el} (${cause.message})`, { cause });
    });
    assert.equal(
      receipt.transactionHash,
      hash,
      `${el} returned ${receipt.transactionHash} for ${hash}`,
    );
    assert.equal(
      receipt.status,
      "success",
      `L1 transaction ${hash} on ${el} has status ${receipt.status}`,
    );
    assert.ok(receipt.blockHash, `Missing L1 inclusion block for ${hash} on ${el}`);
    return receipt;
  }
  const [submitted, observed] = await Promise.all([
    check("el0", waitForTransactionReceipt(wallet, options)),
    check("el1", reader.waitForTransactionReceipt(options)),
  ]);
  assert.equal(
    submitted.blockHash,
    observed.blockHash,
    `L1 clients disagree on inclusion of ${hash} (el0 ${submitted.blockHash}, el1 ${observed.blockHash})`,
  );
  return observed;
}
