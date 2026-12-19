// Historical storage positions of the approved L1Settlement implementation.
// Slot 8 stores the protocol upgrade array length. Its elements are out of line,
// so the Accepted mapping remains at slot 12.
import assert from "node:assert/strict";
import { encodeAbiParameters, keccak256, parseAbiParameters, toHex } from "viem";

const slots = {
  genesisAnchor: 0n,
  latestAcceptedHeight: 4n,
  network: 5n,
  settlementInstance: 6n,
  proofConfigs: 7n,
  upgrades: 8n,
  authorizedDAPublishers: 9n,
  publishedBitmap: 10n,
  authorizedProvers: 11n,
  acceptedRecords: 12n,
  initialProtocolVersion: 13n,
  latestAcceptedExecutionTime: 13n,
  scheduleCommitments: 14n,
};

export function verifySettlementLayout(layout) {
  for (const [name, slot] of Object.entries(slots)) {
    const entry = layout.storage.find(({ label }) => label === name);
    assert.ok(
      entry &&
        entry.offset === (name === "latestAcceptedExecutionTime" ? 4 : 0) &&
        BigInt(entry.slot) === slot,
      "unexpected settlement slot for " + name,
    );
  }
  const mapping = (name) =>
    layout.types[layout.types[layout.storage.find(({ label }) => label === name).type].value];
  const configs = layout.types[layout.storage.find(({ label }) => label === "proofConfigs").type];
  assert.equal(configs.key, "t_bytes32");
  const config = mapping("proofConfigs");
  assert.equal(config.numberOfBytes, "32");
  assert.deepEqual(
    config.members.map(({ label, slot, offset }) => [label, slot, offset]),
    [
      ["verifier", "0", 0],
      ["protocolVersion", "0", 20],
      ["historyVersion", "0", 24],
      ["enabled", "0", 28],
    ],
  );
  const record = mapping("acceptedRecords");
  assert.equal(record.numberOfBytes, "384");
  assert.deepEqual(
    record.members.map(({ label, slot }) => [label, slot]),
    [
      ["batchCommitment", "0"],
      ["proofConfigHash", "1"],
      ["postAnchor", "2"],
    ],
  );
  const field = layout.storage.find(({ label }) => label === "upgrades");
  const entry = layout.types[layout.types[field.type].base];
  assert.equal(entry.numberOfBytes, "32");
  assert.deepEqual(
    entry.members.map(({ label, slot, offset, type }) => [label, slot, offset, type]),
    [
      ["timestamp", "0", 0, "t_uint64"],
      ["version", "0", 8, "t_uint32"],
    ],
    "unexpected protocol upgrade storage layout",
  );
}

export function acceptedSlots(height) {
  const base = BigInt(
    keccak256(
      encodeAbiParameters(parseAbiParameters("uint64,uint256"), [
        BigInt(height),
        slots.acceptedRecords,
      ]),
    ),
  );
  const word = (n) => toHex(n, { size: 32 });
  return {
    config: [slots.network, slots.settlementInstance].map(word),
    record: Array.from({ length: 12 }, (_, i) => word(base + BigInt(i))),
  };
}
