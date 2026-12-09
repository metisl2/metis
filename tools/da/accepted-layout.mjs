// Historical storage positions of the approved L1Settlement implementation.
// Slot 8 stores the Genesis source-profile array length. Its elements are out of line,
// so the Accepted mapping remains at slot 12.
import assert from "node:assert/strict";
import { encodeAbiParameters, keccak256, parseAbiParameters, toHex } from "viem";

export const implementationSlot =
  "0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc";

const slots = {
  network: 5n,
  settlementInstance: 6n,
  settlementProfile: 7n,
  sourceProfiles: 8n,
  publishedBitmap: 10n,
  acceptedRecords: 12n,
};

export function verifySettlementLayout(layout) {
  for (const [name, slot] of Object.entries(slots)) {
    const entry = layout.storage.find(({ label }) => label === name);
    assert.ok(
      entry && entry.offset === 0 && BigInt(entry.slot) === slot,
      "unexpected settlement slot for " + name,
    );
  }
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
    config: [slots.network, slots.settlementInstance, slots.settlementProfile].map(word),
    record: Array.from({ length: 12 }, (_, i) => word(base + BigInt(i))),
  };
}
