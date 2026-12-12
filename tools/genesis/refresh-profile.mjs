import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

process.chdir(fileURLToPath(new URL("../../", import.meta.url)));

const read = (file) => JSON.parse(readFileSync(file, "utf8"));
const write = (file, value) => writeFileSync(file, JSON.stringify(value, null, 2) + "\n");
const keccak = (...words) =>
  execFileSync("cast", ["keccak", "0x" + words.map((word) => word.slice(2)).join("")], {
    encoding: "utf8",
  }).trim();
const names = [
  "HubInitial",
  "HubIntermediate",
  "L2RequestHub",
  "L2DepositEscrow",
  "L2OperationsVault",
];
const [initial, intermediate, hub, escrow, vault] = names.map((name) =>
  keccak(read(`contracts/out/${name}.sol/${name}.json`).deployedBytecode.object),
);
const profilePath = "genesis/profile.json";
const policyPath = "protocol/signature-policy.json";
const profile = read(profilePath);
const policy = read(policyPath);
const algorithms = policy.profiles[profile.ProtocolProfileID];
if (!Array.isArray(algorithms)) throw Error("Missing source Profile signature policy");
const baseExecution = "0x52e5d243975a1e4022a5d9f69294bce49f7358e7e5f06773a2b0ff44741e747e";
const baseProtocol = "0x86bb0c47969683437f303ecf5e0d2ad4e93776d37b070b3c2b236894b0bdc975";
const maximumPending = read("spec/state/key-reveal.json").requestLifecycle.maximumPending;
const uint64 = (value) => "0x" + value.toString(16).padStart(16, "0");

profile.DepositEscrowCodeHash = escrow;
profile.OperationsVaultCodeHash = vault;
profile.HubCodeHashes = [initial, intermediate, hub];
profile.ExecutionProfileID = keccak(baseExecution, ...profile.HubCodeHashes, escrow, vault);
profile.ProtocolProfileID = keccak(
  baseProtocol,
  profile.ExecutionProfileID,
  uint64(maximumPending),
);
policy.profiles = {
  [profile.ProtocolProfileID]: algorithms,
  [keccak(profile.ProtocolProfileID, initial)]: algorithms,
  [keccak(profile.ProtocolProfileID, intermediate)]: algorithms,
};
write(profilePath, profile);
write(policyPath, policy);

for (const file of [
  "spec/genesis/manifest.json",
  "spec/testvectors/migration/network/manifest.json",
]) {
  write(file, { ...read(file), ExecutionProfileID: profile.ExecutionProfileID });
}

const testKeys = "internal/testkeys/key.go";
writeFileSync(
  testKeys,
  readFileSync(testKeys, "utf8").replace(
    /(?<=var Profile = common.HexToHash\(")0x[0-9a-f]{64}/,
    profile.ProtocolProfileID,
  ),
);
