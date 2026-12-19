// Rebuild the HistoryRegistry identifiers with explicit, big-endian ABI words.
// The captured Beacon roots are independent of the contract and its encoding.
import { emit, keccak, readVector, uintLE } from "./reference.mjs";

const raw = (value) => Buffer.from(value.slice(2), "hex");
const word = (n) => Buffer.concat([Buffer.alloc(24), uintLE(n, 8).reverse()]);
const domain = Buffer.from(keccak(Buffer.from("METIS_HISTORY_CHECKPOINT_V1")), "hex");
const registration = readVector(process.argv[2] ?? "da/history-checkpoint.json");
const preimage = Buffer.concat([
  domain,
  raw(registration.Network),
  raw(registration.Instance),
  word(registration.Epoch),
  word(registration.Slot),
  raw(registration.BlockRoot),
  raw(registration.StateRoot),
  word(registration.HistoryVersion),
]);
if (preimage.length !== 256) throw Error("checkpoint preimage size");
emit({ ...registration, CheckpointID: "0x" + keccak(preimage) });
