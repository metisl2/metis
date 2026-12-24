import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { concatHex, decodeFunctionData, keccak256, zeroHash } from "viem";
import { checkOpening } from "./genesis.mjs";
import { legacyBatch, checkBatch } from "./legacy.mjs";

const read = (path) => JSON.parse(readFileSync(new URL("../../" + path, import.meta.url)));
const v = read("spec/testvectors/migration/asset-approval.json");
const { abi } = read("contracts/out/Bridge.sol/ILegacyAdmission.json");
const fixture = (generations, root) => ({
  Instance: v.L2Network,
  GenericBridge: {
    Registry: { Account: v.L1Registry },
    Hub: { Account: v.L1Hub },
    Receiver: { Account: v.L1Dispatcher },
    Escrow: { Account: v.L1Escrow },
    L1METISToken: v.METIS,
  },
  Migration: {
    ApprovedMappings: root,
    PreservedTokens: [
      { L1Token: v.Approval.Registration.L1Token, L2Asset: v.Approval.Registration.L2Asset },
    ],
    AssetApprovals: generations.map((Generation) => ({
      ...v.Approval,
      Registration: { ...v.Approval.Registration, Generation },
    })),
  },
});
const token = v.Approval.Registration.L1Token;
const batch = (generations, root) =>
  legacyBatch(fixture(generations, root), v.L1Network, v.ControllerCodeHash, token);
const decode = (data) => decodeFunctionData({ abi, data }).args[0];

test("Legacy preflight uses original leaves, complete proofs and increasing generations", () => {
  assert.equal(batch([], zeroHash).data, null);
  const single = batch([1], v.Root);
  assert.equal(single.domain, v.Domain);
  assert.deepEqual(single.commitments, [v.Root]);
  assert.deepEqual(decode(single.data)[0].proof, []);
  const full = batch([7, 1, 3], v.ThreeLeafRoot);
  assert.deepEqual(batch([3, 7, 1], v.ThreeLeafRoot), full);
  assert.deepEqual(full.commitments, [v.ThreeLeaves[1], v.ThreeLeaves[2], v.ThreeLeaves[0]]);
  const entries = decode(full.data);
  assert.deepEqual(
    entries.map((r) => r.registration.generation),
    [1, 3, 7],
  );
  for (const [i, r] of entries.entries()) {
    const computed = r.proof.reduce(
      (a, b) => keccak256(concatHex([a, b].sort())),
      full.commitments[i],
    );
    assert.equal(computed, v.ThreeLeafRoot);
  }
  assert.throws(() => batch([1, 1], v.Root), /duplicate/);
  assert.throws(() => batch([1, 3], v.ThreeLeafRoot), /root differs/);
  assert.throws(
    () => legacyBatch(fixture([1], v.Root), v.L1Network, v.ControllerCodeHash, v.METIS),
    /no approval/,
  );
});
test("the original contract is reserved before approval and cannot be restricted to one direction", () => {
  const m = fixture([], zeroHash);
  const opening = { approvedMappings: zeroHash, tokens: [], amounts: [] };
  assert.deepEqual(checkOpening(opening, m).preservedTokens, m.Migration.PreservedTokens);
  m.Migration.PreservedTokens.push(m.Migration.PreservedTokens[0]);
  assert.throws(() => checkOpening(opening, m), /duplicate inherited/);
  const active = fixture([1], v.Root);
  const batch = () => legacyBatch(active, v.L1Network, v.ControllerCodeHash, token);
  for (const mask of [1, 2]) {
    active.Migration.AssetApprovals[0].Registration.Directions = mask;
    assert.throws(batch, /both directions/);
  }
  active.Migration.AssetApprovals[0].Registration.Directions = 3;
  active.Migration.PreservedTokens[0].L2Asset = v.L1Hub;
  assert.throws(batch, /original token pair/);
});

test("an installed higher generation prevents the pinned registration simulation", async () => {
  const pending = batch([7, 1, 3], v.ThreeLeafRoot);
  const owner = v.L1Hub;
  const at = { blockHash: v.L2Network, requireCanonical: true };
  const client = {
    async getCode({ address, ...ref }) {
      assert.equal(address, v.L1Registry);
      assert.deepEqual(ref, at);
      return "0x42";
    },
    async readContract({ functionName, args, blockHash, requireCanonical }) {
      assert.deepEqual({ blockHash, requireCanonical }, at);
      if (functionName === "hasLegacyToken") {
        assert.deepEqual(args, [token]);
        return true;
      }
      if (functionName === "legacyUnderlying") {
        assert.deepEqual(args, [v.Approval.Registration.L2Asset]);
        return token;
      }
      return { assetDomain: v.Domain, approvedMappings: v.ThreeLeafRoot, owner }[functionName];
    },
    async call(request) {
      assert.deepEqual(request, { to: v.L1Registry, account: owner, data: pending.data, ...at });
      for (const e of decode(request.data))
        if (e.registration.generation <= 2) throw Error("generation already overtaken");
    },
  };
  const simulate = () =>
    checkBatch(
      client,
      v.L2Network,
      v.L1Registry,
      owner,
      pending,
      v.ThreeLeafRoot,
      keccak256("0x42"),
    );
  await assert.rejects(simulate(), /overtaken/);
  client.call = async () => ({});
  const plan = await simulate();
  assert.equal(plan.data, pending.data);
  assert.equal(plan.blockHash, v.L2Network);
  const read = client.readContract;
  client.readContract = async (q) => (q.functionName === "legacyUnderlying" ? v.L1Hub : read(q));
  await assert.rejects(simulate(), /reservation differs/);
  client.getCode = async () => "0x43";
  await assert.rejects(simulate(), /runtime differs/);
});

test("opening covers each approved tranche without adding the same underlying twice", () => {
  const m = fixture([7, 1, 3], v.ThreeLeafRoot);
  const n = 9007199254740993n;
  for (const approval of m.Migration.AssetApprovals)
    approval.Funding = { ...approval.Funding, AttributableBacking: n };
  const legacy = { approvedMappings: v.ThreeLeafRoot, tokens: [token], amounts: [String(n)] };
  checkOpening(legacy, m);
  assert.throws(() => checkOpening({ ...legacy, amounts: [String(n - 1n)] }, m), /below approved/);
  assert.throws(
    () => checkOpening({ ...legacy, tokens: [token, token], amounts: [n, n] }, m),
    /invalid opening/,
  );
  assert.throws(() => checkOpening({ ...legacy, tokens: [v.METIS] }, m), /invalid opening/);
  assert.throws(
    () => checkOpening({ ...legacy, approvedMappings: zeroHash }, m),
    /approved mappings/,
  );
});
