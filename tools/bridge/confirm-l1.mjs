import assert from "node:assert/strict";
import { waitForTransactionReceipt } from "viem/actions";

// The next estimate and nonce lookup use the submitting EL, which can lag
// behind the independent reader even for a transaction it submitted itself.
export async function confirmL1(wallet, reader, hash) {
  const options = { hash, checkReplacement: false, pollingInterval: 500, timeout: 180_000 };
  const [submitted, observed] = await Promise.all([
    waitForTransactionReceipt(wallet, options),
    reader.waitForTransactionReceipt(options),
  ]);
  for (const receipt of [submitted, observed]) {
    assert.equal(receipt.transactionHash, hash);
    assert.equal(receipt.status, "success");
    assert.ok(receipt.blockHash, "Missing L1 inclusion block");
  }
  assert.equal(submitted.blockHash, observed.blockHash, "L1 clients disagree on inclusion");
  return observed;
}
