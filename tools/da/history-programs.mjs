// Two development verifiers for the same protocol, History and DA versions.
// Freeze the local recovery policy before either proof is pinned.
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  http,
  keccak256,
  stringToHex,
} from "viem";
import { deployer, upgradeOwner } from "../bridge/accounts.mjs";
import { settlementConfig } from "../deployment/l1.mjs";
import { parseProtocolJSON, stringifyProtocolJSON } from "./protocol-json.mjs";

const [work, action] = process.argv.slice(2);
const load = (name) => parseProtocolJSON(readFileSync(join(work, name + ".json")));
const { config } = load("settlement-deployment/plan");
const { el0 } = load("sources");
assert.equal(config.development, true);
assert.equal(config.upgradeOwner, upgradeOwner.address);
const chain = defineChain({
  id: 754157,
  name: "Settlement development",
  nativeCurrency: { name: "ETH", symbol: "ETH", decimals: 18 },
  rpcUrls: { default: { http: [el0] } },
});
const reader = createPublicClient({ chain, transport: http(el0) });
assert.equal(await reader.getChainId(), chain.id);
const wallet = createWalletClient({ chain, transport: http(el0) });
const artifact = (name) =>
  JSON.parse(readFileSync("contracts/out/" + name + ".sol/" + name + ".json"));
const settlement = { address: load("route").address, abi: artifact("L1Settlement").abi };
const id = (part) => keccak256(stringToHex("Metis.Dev.NativeHistory." + part));
const { proofConfigHash, settlementProgramCommitment } = settlementConfig({
  ...config,
  settlementProgram: {
    aggregationProgramID: id("Aggregation"),
    childProgramsCommitment: id("Children"),
    verificationKeyCommitment: id("Key"),
    backendJournalSchema: id("Journal"),
  },
});
assert.notEqual(proofConfigHash, config.proofConfigHash);

async function mined(tx) {
  const receipt = await reader.waitForTransactionReceipt({
    hash: await tx,
    pollingInterval: 500,
    timeout: 120000,
  });
  assert.equal(receipt.status, "success");
  return receipt;
}

if (action === "install") {
  const fixture = artifact("DevelopmentProofFixtures");
  const { contractAddress: verifier } = await mined(
    wallet.deployContract({
      account: deployer,
      abi: fixture.abi,
      bytecode: fixture.bytecode.object,
    }),
  );
  await mined(
    wallet.writeContract({
      ...settlement,
      account: upgradeOwner,
      functionName: "approveProofConfig",
      args: [
        config.initialProtocolVersion,
        config.historyVersion,
        { verifier, configHash: proofConfigHash },
        settlementProgramCommitment,
      ],
    }),
  );
  writeFileSync(
    join(work, "history-approval.json"),
    stringifyProtocolJSON({
      ...load("recovery-approval"),
      NativeProofConfigHash: proofConfigHash,
    }),
    { flag: "wx" },
  );
} else {
  assert.equal(action, "retire");
  assert.equal(load("first.accepted").proofConfigHash, proofConfigHash);
  await mined(
    wallet.writeContract({
      ...settlement,
      account: upgradeOwner,
      functionName: "disableProofConfig",
      args: [proofConfigHash],
    }),
  );
}
const read = (key) =>
  reader.readContract({ ...settlement, functionName: "proofConfigs", args: [key] });
const native = await read(proofConfigHash);
const current = await read(config.proofConfigHash);
assert.notEqual(native[0], current[0]);
assert.deepEqual(native.slice(1, 3), current.slice(1, 3));
assert.equal(native[3], action === "install");
assert.equal(current[3], true);
