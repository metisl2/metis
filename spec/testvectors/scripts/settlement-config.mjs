// Use explicit 32-byte ABI words independently of the contract and deployment planner.
// Change only the candidate activation time to separate the two public inputs.
import { emit, keccak, uintLE } from "./reference.mjs";

const fill = (byte, size = 32) => Buffer.alloc(size, byte);
const hex = (bytes) => "0x" + bytes.toString("hex");
const hash = (...words) => Buffer.from(keccak(Buffer.concat(words)), "hex");
const domain = (name) => hash(Buffer.from(name));
const word = (n) => Buffer.concat([fill(0, 24), uintLE(n, 8).reverse()]);
const network = fill(0x11);
const genesisHash = fill(0x22);
const history = fill(0xab, 20);
const historyInstance = fill(0x33);
const gloasEpoch = 100;
const slotsPerEpoch = 8;
const historyVersion = 1;
const initialProtocolVersion = 1;
const upgradeTimestamps = [1000, 1100];
const upgradeVersions = [2, 3];
const program = [0x77, 0x88, 0x99, 0xaa].map((n) => fill(n));
const settlementProgramCommitment = hash(domain("METIS_SETTLEMENT_PROGRAM_V1"), ...program);
function inputs(protocolVersion, count, times, history = historyVersion) {
  // abi.encode(domain, initialVersion, (uint64,uint32)[]). The offset is
  // relative to the tuple start and the array includes this version's entry.
  const schedule = hash(
    domain("METIS_SOURCE_PROFILE_SCHEDULE_V1"),
    word(initialProtocolVersion),
    word(96),
    word(count),
    ...upgradeVersions.slice(0, count).flatMap((v, i) => [word(times[i]), word(v)]),
  );
  // The eight static words describe the rules. The network and Registry
  // deployment below are independently authenticated by the caller.
  const proofConfig = hash(
    domain("METIS_SETTLEMENT_PROFILE_CONFIG_V1"),
    word(protocolVersion),
    word(1),
    domain("METIS_DA_BLOB_KZG_V1"),
    domain("METIS_BLOB_ROOT_V1"),
    word(history),
    settlementProgramCommitment,
    domain("METIS_SETTLEMENT_PUBLIC_VALUES_V2"),
  );
  return { protocolVersion, scheduleCommitment: hex(schedule), proofConfigHash: hex(proofConfig) };
}
const prefixes = [initialProtocolVersion, ...upgradeVersions].map((v, i) =>
  inputs(v, i, upgradeTimestamps),
);
const candidateTimestamp = 1001;
const candidate = { timestamp: candidateTimestamp, ...inputs(2, 1, [candidateTimestamp]) };

emit({
  network: hex(network),
  genesisHash: hex(genesisHash),
  history: hex(history),
  historyInstance: hex(historyInstance),
  gloasEpoch,
  slotsPerEpoch,
  settlementProgram: {
    aggregationProgramID: hex(program[0]),
    childProgramsCommitment: hex(program[1]),
    verificationKeyCommitment: hex(program[2]),
    backendJournalSchema: hex(program[3]),
  },
  historyVersion,
  initialProtocolVersion,
  upgradeTimestamps,
  upgradeVersions,
  settlementProgramCommitment: hex(settlementProgramCommitment),
  prefixes,
  candidate,
  // Hold the program constant to isolate the effect of the history rules.
  historyUpgrade: {
    historyVersion: 2,
    prefixes: [initialProtocolVersion, ...upgradeVersions].map((v, i) =>
      inputs(v, i, upgradeTimestamps, 2),
    ),
  },
});
