import { strict as assert } from "node:assert";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import {
  bridgeStatus,
  isTerminal,
  messageStatusSlot,
  assetCommitments,
  bridgeRootIdentityID,
  genericCommitments,
} from "./bridge.ts";

test("Generic commitments for both source fee bases", () => {
  const integers = new Set([
    "sourceChainId",
    "targetChainId",
    "sourceNonce",
    "feeVersion",
    "amountWei",
    "targetGasLimit",
  ]);
  const cases = JSON.parse(
    readFileSync(new URL("../spec/testvectors/bridge/generic.json", import.meta.url), "utf8"),
    (name, value) => (integers.has(name) ? BigInt(value) : value),
  );
  for (const { descriptor, message, ...expected } of cases) {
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
    "mappingServiceGasUnits",
  ]);
  const cases = JSON.parse(
    readFileSync(new URL("../spec/testvectors/bridge/asset.json", import.meta.url), "utf8"),
    (key, value) => (integers.has(key) ? BigInt(value) : value),
  );
  for (const { descriptor, message, mappingServiceGasUnits, ...expected } of cases) {
    assert.deepEqual(assetCommitments(descriptor, message, mappingServiceGasUnits), expected);
    const swapped = {
      ...message,
      recipient: message.refundRecipient,
      refundRecipient: message.recipient,
    };
    assert.notEqual(
      assetCommitments(descriptor, swapped, mappingServiceGasUnits).messageID,
      expected.messageID,
    );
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
