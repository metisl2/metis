import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

process.chdir(fileURLToPath(new URL("../../", import.meta.url)));

const read = (file) => JSON.parse(readFileSync(file, "utf8"));
const rules = read("spec/protocol/v1.json");
for (const [name, approved] of [
  ["L2RequestHub", rules.HubCodeHash],
  ["L2DepositEscrow", rules.DepositEscrowCodeHash],
  ["L2OperationsVault", rules.OperationsVaultCodeHash],
]) {
  const code = read(`contracts/out/${name}.sol/${name}.json`).deployedBytecode.object;
  const hash = execFileSync("cast", ["keccak", code], { encoding: "utf8" }).trim();
  if (hash !== approved) throw Error(name + " differs from approved V1 code: " + hash);
}
