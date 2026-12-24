import assert from "node:assert/strict";

// Bind RPC metadata to the signed Beacon root and the locally recomputed
// execution hash. The execution RPC's hash field is not part of the RLP.
export function checkReference(anchor, header, execution) {
  assert.equal(header.finalized, true);
  assert.equal(header.execution_optimistic, false);
  assert.equal(header.data.canonical, true);
  assert.equal(header.data.root, anchor.Finality, "reference finalized Beacon root");
  assert.equal(Number(header.data.header.message.slot), anchor.BeaconSlot, "reference Beacon slot");
  assert.equal(execution.hash, anchor.Execution, "reference execution hash");
  assert.equal(Number(execution.number), anchor.Number, "reference execution height");
}
