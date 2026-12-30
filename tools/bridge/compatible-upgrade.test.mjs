import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { setImmediate } from "node:timers/promises";
import { keccak256, toHex } from "viem";
import { deployer, upgradeOwner } from "./accounts.mjs";
import { compatibleUpgrade } from "./compatible-upgrade.mjs";

test(
  "ProxyAdmin waits for both ELs to confirm the implementation deployment",
  { timeout: 10000 },
  async (t) => {
    const work = mkdtempSync(join(tmpdir(), "compatible-upgrade-"));
    t.after(() => rmSync(work, { recursive: true, force: true }));
    const address = toHex(1, { size: 20 });
    const admin = toHex(2, { size: 20 });
    const implementation = toHex(3, { size: 20 });
    const deployed = toHex(4, { size: 20 });
    const codeHash = keccak256("0x22");
    const contracts = {
      Hub: { address, admin, implementation },
      HubImplementation: {
        address: implementation,
        transactionHash: toHex(5, { size: 32 }),
        initCodeHash: keccak256("0x11"),
        codeHash,
      },
    };
    mkdirSync(join(work, "bridge-deployment"));
    writeFileSync(join(work, "bridge-deployment/addresses.json"), JSON.stringify({ contracts }));

    const hash = toHex(6, { size: 32 });
    const receipt = {
      transactionHash: hash,
      contractAddress: deployed,
      blockHash: toHex(7, { size: 32 }),
      status: "success",
      blockNumber: 1n,
    };
    for (const scenario of ["el0 delayed", "el1 delayed", "disagreement", "el0 reorg"]) {
      let included = true;
      const sent = [];
      const release = Promise.withResolvers();
      const stop = new Error("reached upgrade submission");
      const wallet = {
        sendTransaction: async ({ account, data }) => {
          assert.equal(account.address, deployer.address);
          sent.push(data);
          return hash;
        },
        request: async ({ method, params }) => {
          assert.equal(method, "eth_getTransactionReceipt");
          assert.deepEqual(params, [hash]);
          if (scenario === "el0 delayed") await release.promise;
          return included ? { ...receipt, status: "0x1", blockNumber: "0x1" } : null;
        },
        writeContract: async ({ account, functionName, args }) => {
          assert.equal(account.address, upgradeOwner.address);
          assert.deepEqual(args, [address, deployed, "0x"]);
          sent.push(functionName);
          throw stop;
        },
      };
      const reader = {
        chain: { id: 754157 },
        getCode: async () => "0x22",
        readContract: async () => upgradeOwner.address,
        getTransaction: async () => ({ to: null, input: "0x11" }),
        simulateContract: async ({ account }) => {
          const data = { errorName: "OwnableUnauthorizedAccount", args: [account.address] };
          throw Object.assign(new Error("not owner"), { walk: () => ({ data }) });
        },
        getTransactionReceipt: async () => receipt,
        waitForTransactionReceipt: async () => {
          if (scenario === "el1 delayed" || scenario === "el0 reorg") return release.promise;
          if (scenario === "disagreement") return { ...receipt, blockHash: toHex(8, { size: 32 }) };
          return receipt;
        },
      };
      const result = compatibleUpgrade(
        work,
        reader,
        wallet,
        "Hub",
        { Account: address, CodeHash: codeHash },
        async () => true,
      );
      if (scenario === "disagreement") {
        await assert.rejects(result, /disagree on inclusion/);
        assert.deepEqual(sent, ["0x11"]);
        continue;
      }
      // All other operations complete in microtasks. Stop at the next actual wallet call.
      const reorg = scenario === "el0 reorg";
      const done = assert.rejects(result, reorg ? /el0.*receipt/i : (error) => error === stop);
      await setImmediate();
      assert.deepEqual(sent, ["0x11"]);
      // el0 can lose the deployment before el1 reports its original inclusion.
      if (reorg) included = false;
      release.resolve(receipt);
      await done;
      assert.deepEqual(sent, reorg ? ["0x11"] : ["0x11", "upgradeAndCall"]);
    }
  },
);
