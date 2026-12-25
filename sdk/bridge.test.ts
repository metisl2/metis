import { strict as assert } from "node:assert";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { createMPTFromProof } from "@ethereumjs/mpt";
import { fromRlp, hexToBytes, keccak256, toHex, type Hex } from "viem";
import { accountStorageRoot } from "./outbox-opening.ts";
import {
  bridgeStatus,
  bridgeEnvelope,
  bridgeMessageID,
  isTerminal,
  messageStatusSlot,
  assetCommitments,
  bridgeRootIdentityID,
  genericCommitments,
} from "./bridge.ts";

test("Generic commitments for both directions", () => {
  const integers = new Set([
    "sourceChainId",
    "targetChainId",
    "sourceNonce",
    "feeVersion",
    "amountWei",
    "targetGas",
  ]);
  const cases = JSON.parse(
    readFileSync(new URL("../spec/testvectors/bridge/generic.json", import.meta.url), "utf8"),
    (name, value) => (integers.has(name) ? BigInt(value) : value),
  );
  for (const {
    descriptor,
    message,
    sourceDomain,
    canonical,
    messageID,
    leaf,
    sourceKey,
  } of cases) {
    const expected = { sourceDomain, canonical, messageID, leaf, sourceKey };
    assert.deepEqual(genericCommitments(descriptor, message), expected);
    assert.throws(
      () => genericCommitments({ ...descriptor, bridgeVersion: 2 }, message),
      /unsupported bridge version/,
    );
    assert.throws(
      () => genericCommitments({ ...descriptor, direction: 2 }, message),
      /invalid bridge direction/,
    );
    const other = genericCommitments(
      { ...descriptor, outboxInstanceId: descriptor.sourceNetworkInstanceId },
      message,
    );
    assert.notEqual(other.messageID, expected.messageID);
    assert.notEqual(other.sourceKey, expected.sourceKey);
  }
});

test("authenticated root identity matches the dispatcher cache key", () => {
  const { identity, id } = JSON.parse(
    readFileSync(new URL("../spec/testvectors/bridge/root.json", import.meta.url), "utf8"),
    (key, value) => (typeof value === "number" && key !== "bridgeVersion" ? BigInt(value) : value),
  );
  assert.equal(bridgeRootIdentityID(identity), id);
  for (const change of [
    { epochCount: 0n },
    { epochCapacity: 1n << 33n },
    { epochStartNonce: identity.epochStartNonce + 1n },
    { rootGlobalCount: identity.rootGlobalCount + 1n },
  ])
    assert.throws(() => bridgeRootIdentityID({ ...identity, ...change }), /invalid root epoch/);
  assert.throws(
    () => bridgeRootIdentityID({ ...identity, bridgeVersion: 0 }),
    /unsupported bridge version/,
  );
});

test("AssetTransfer commitments bind a full-width principal and both recipients", () => {
  const integers = new Set([
    "sourceChainId",
    "targetChainId",
    "sourceNonce",
    "feeVersion",
    "amountWei",
    "amount",
    "serviceGasUnits",
  ]);
  const cases = JSON.parse(
    readFileSync(new URL("../spec/testvectors/bridge/asset.json", import.meta.url), "utf8"),
    (key, value) => (integers.has(key) ? BigInt(value) : value),
  );
  for (const {
    descriptor,
    message,
    sourceDomain,
    canonical,
    messageID,
    leaf,
    sourceKey,
  } of cases) {
    const expected = { sourceDomain, canonical, messageID, leaf, sourceKey };
    assert.deepEqual(assetCommitments(descriptor, message), expected);
    assert.notEqual(bridgeMessageID(sourceDomain, message.sourceNonce + 1n, canonical), messageID);

    const swapped = {
      ...message,
      recipient: message.refundRecipient,
      refundRecipient: message.recipient,
    };
    assert.notEqual(assetCommitments(descriptor, swapped).messageID, expected.messageID);
  }
});

test("both Dispatcher proofs use the slot-zero status mapping", () => {
  const vector = JSON.parse(
    readFileSync(
      new URL("../spec/testvectors/bridge/message-status.json", import.meta.url),
      "utf8",
    ),
  );
  assert.equal(messageStatusSlot(vector.messageID), vector.slot);
  assert.deepEqual(bridgeStatus, vector.status);
  assert.deepEqual(Object.values(bridgeStatus).filter(isTerminal), vector.terminal);
});

test("Dispatcher status at the orphaned and replacement Ethereum blocks", async () => {
  const fixture = JSON.parse(
    readFileSync(new URL("./testdata/dispatcher-reorg.json", import.meta.url), "utf8"),
  );
  const slot = messageStatusSlot(fixture.messageID);
  assert.equal(slot, fixture.slot);
  assert.notEqual(fixture.orphan694.blockHash, fixture.canonical694.blockHash);
  // The captured state roots are inputs. Canonicality was checked by the live clients.
  // Disabled is 4. A zero status has no entry in the storage trie.
  for (const [block, expected] of [
    [fixture.canonical692, "0x04"],
    [fixture.orphan694, "0x04"],
    [fixture.canonical694, null],
  ] as const) {
    const root = await accountStorageRoot(
      block.stateRoot,
      fixture.dispatcher,
      fixture.codeHash,
      block.account,
    );
    const nodes: Hex[] = block.storage;
    assert.equal(keccak256(nodes[0]), root);
    const trie = await createMPTFromProof(
      nodes.map((node) => hexToBytes(node)),
      { root: hexToBytes(root) },
    );
    const value = await trie.get(hexToBytes(keccak256(slot)), true);
    assert.equal(value ? fromRlp(toHex(value), "hex") : null, expected, block.blockHash);
  }
});

test("reject malformed archives", () => {
  const wire = JSON.parse(
    readFileSync(new URL("../spec/testvectors/bridge/wire.json", import.meta.url), "utf8"),
  );
  for (const { reason, raw } of wire.bad) assert.throws(() => bridgeEnvelope(raw), reason);
  assert.equal(
    bridgeMessageID(wire.maxNonce.sourceDomain, (1n << 64n) - 1n, wire.maxNonce.canonical),
    wire.maxNonce.messageID,
  );
});
