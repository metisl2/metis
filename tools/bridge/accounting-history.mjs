// A matching RPC event alone cannot establish history completeness. The reader
// follows authenticated parent hashes and opens the entire receipt trie of
// every block whose bloom can contain one of the selected contracts.
import { execFileSync } from "node:child_process";
import assert from "node:assert/strict";
import { decodeEventLog, toEventSelector, toHex } from "viem";
import { parseProtocolJSON, stringifyProtocolJSON } from "../da/protocol-json.mjs";

// Receipts and account openings can exceed Node's 1 MiB child output limit.
export const historyBufferBytes = 256 * 1024 * 1024;

export function archiveLogs({ endpoint, archive, head, height, from, contracts, anchors }) {
  const request = {
    Archive: archive,
    Head: head,
    Height: BigInt(height),
    From: BigInt(from),
    Contracts: contracts,
    Anchors: anchors.map(({ number, hash }) => ({ Height: BigInt(number), Hash: hash })),
  };
  if (endpoint !== "--offline") {
    assert(endpoint, "missing receipt RPC");
    request.RPC = endpoint;
  }
  return parseProtocolJSON(
    execFileSync("go", ["run", "./tools/bridge/history"], {
      input: stringifyProtocolJSON(request),
      maxBuffer: historyBufferBytes,
    }),
  );
}

export function events(logs, address, abi, name) {
  const selector = toEventSelector(abi.find((e) => e.type === "event" && e.name === name));
  return logs
    .filter((l) => BigInt(l.address) === BigInt(address) && l.topics[0] === selector)
    .map((l) => ({
      ...decodeEventLog({ abi, data: l.data, topics: l.topics, strict: true }).args,
      blockHash: l.BlockHash,
      receipt: l.Receipt,
      index: l.Index,
    }));
}

export function appliedOrigin(word, network) {
  const read = (n) => word(toHex(n, { size: 32 }));
  const sequence = BigInt(read(0n));
  assert(sequence < 1n << 64n, "malformed origin sequence");
  assert.equal(read(1n), network, "unexpected origin network");
  const slot = 2n + 4n * (sequence % 16n);
  return { number: String(BigInt.asUintN(64, BigInt(read(slot)))), hash: read(slot + 1n) };
}
