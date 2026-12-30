import assert from "node:assert/strict";
import { keccak256 } from "viem";
import { getTransactionReceipt, waitForTransactionReceipt } from "viem/actions";

export async function sendSignedL1(wallet, reader, serializedTransaction) {
  const hash = keccak256(serializedTransaction);
  // Pending and mined transactions both count. Only an explicit null from
  // each endpoint permits a broadcast. An RPC failure stops recovery.
  const lookup = { method: "eth_getTransactionByHash", params: [hash] };
  if ((await wallet.request(lookup)) === null && (await reader.request(lookup)) === null) {
    await wallet.sendRawTransaction({ serializedTransaction });
  }
  return confirmL1(wallet, reader, hash);
}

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
  async function agree(el0, el1) {
    const [submitted, observed] = await Promise.all([check("el0", el0), check("el1", el1)]);
    assert.equal(
      submitted.blockHash,
      observed.blockHash,
      `L1 clients disagree on inclusion of ${hash} (el0 ${submitted.blockHash}, el1 ${observed.blockHash})`,
    );
    return observed;
  }
  await agree(
    waitForTransactionReceipt(wallet, options),
    reader.waitForTransactionReceipt(options),
  );
  // A reorg can orphan the first receipt while the other EL is still catching up.
  return agree(getTransactionReceipt(wallet, { hash }), reader.getTransactionReceipt({ hash }));
}
