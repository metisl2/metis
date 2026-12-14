import assert from "node:assert/strict";
import test from "node:test";
import {
  createPublicClient,
  custom,
  encodeAbiParameters,
  maxUint64,
  parseAbiParameters,
  size,
  toFunctionSelector,
  toHex,
  type Hex,
} from "viem";
import { encodeSetParameters } from "./execution.ts";
import { prepareSequencerKeyRotation } from "./key-reveal.ts";
import {
  getDepositStatus,
  getSequencerPolicy,
  prepareMemberRequest,
  preparePolicyUpdate,
  prepareRewardFunding,
  prepareSequencerAdministration,
  previewOffer,
} from "./native.ts";

const hub = toHex(1100, { size: 20 });
const treasury = toHex(1102, { size: 20 });
const owner = toHex(3, { size: 20 });
const nominee = toHex(4, { size: 20 });
function wallet(lastRequest = 7n, exiting = false) {
  return createPublicClient({
    transport: custom({
      async request({ method, params }) {
        if (method === "eth_blockNumber") return "0x9";
        if (method === "metis_getNativeConfig")
          return {
            Head: { H: 10, E: 9 },
            minBondGwei: "0x64",
            maxBidGwei: "0xc8",
            slashGwei: "0x1",
            maxBondGwei: "0x3e8",
            maxBondBoostBPS: "0x7d0",
            FixedRewardGwei: "0x1",
            jailSeconds: "0x3c",
            MaturityDelaySeconds: "0x5",
            maxSequencers: "0x40",
            lastSequencerIndex: toHex(maxUint64),
            registeredSequencerIndices: ["0x0", toHex(maxUint64)],
            activeSequencerIndices: ["0x1"],
          };
        if (method === "metis_getSequencer") {
          assert.equal(params[1], "0xa");
          assert.ok(params[0] === "0x0" || params[0] === toHex(maxUint64));
          return {
            owner,
            activeGwei: params[0] === "0x0" ? "0x63" : "0xc8",
            registered: true,
            permission: true,
            slashRestricted: false,
            jailUntil: "0xff",
          };
        }
        assert.equal(params[1], "0x9");
        if (method === "eth_getBalance") return toHex(3_000_000_000n);
        assert.equal(method, "eth_call");
        const data: Hex = params[0].data;
        switch (data.slice(0, 10)) {
          case toFunctionSelector("owner()"):
            return encodeAbiParameters([{ type: "address" }], [owner]);
          case toFunctionSelector("sequencers(uint64)"):
            assert.equal(BigInt("0x" + data.slice(10)), 0n);
            return encodeAbiParameters(parseAbiParameters("address,bool,uint64"), [
              owner,
              exiting,
              lastRequest,
            ]);
          case toFunctionSelector("pendingOwners(uint64)"):
            return encodeAbiParameters(parseAbiParameters("address,uint64"), [nominee, 5n]);
          case toFunctionSelector("exported()"):
            return encodeAbiParameters([{ type: "uint64" }], [7n]);
          default:
            throw Error("unexpected contract read");
        }
      },
    }),
  });
}

test("Owner funding requires an explicit index, pinned identity and a free slot", async () => {
  const input = { caller: owner, sequencerIndex: 0n, amountGwei: 2n, action: "topUp" as const };
  for (const [action, selector] of [
    ["topUp", "0x699aeb77"],
    ["topUpBid", "0x422bd408"],
  ] as const) {
    const tx = await prepareMemberRequest(wallet(), hub, { ...input, action });
    assert.deepEqual(tx, { to: hub, value: 2_000_000_000n, data: selector + "0".repeat(64) });
  }
  for (const override of [
    { caller: nominee },
    { sequencerIndex: undefined as unknown as bigint },
    { amountGwei: 0n },
    { amountGwei: maxUint64 + 1n },
    { refund: owner },
  ]) {
    await assert.rejects(prepareMemberRequest(wallet(), hub, { ...input, ...override }));
  }
  await assert.rejects(prepareMemberRequest(wallet(8n), hub, input), /export of request 8/);
  await assert.rejects(prepareMemberRequest(wallet(7n, true), hub, input), /Exiting/);
  const consent = {
    action: "acceptOwner" as const,
    caller: nominee,
    nomination: 5n,
    sequencerIndex: 0n,
  };
  await assert.rejects(
    prepareMemberRequest(wallet(), hub, { ...consent, nomination: 4n }),
    /Nominee/,
  );
  assert.equal(size((await prepareMemberRequest(wallet(), hub, consent)).data), 68);
  const key = prepareSequencerKeyRotation(hub, {
    entity: 0n,
    keyID: toHex(1, { size: 32 }),
    refund: owner,
    daFeeWei: 1n,
  });
  assert.equal(key.data.slice(10, 74), "0".repeat(64));
});

test("only Treasury spends the nonrefundable pool contribution and removal has no recipient", async () => {
  const funding = await prepareRewardFunding(wallet(), treasury, owner, 2n);
  assert.equal(funding.remainingWei, 1_000_000_000n);
  assert.deepEqual(funding.transaction, {
    to: treasury,
    value: 0n,
    data: "0xd03ba4d1" + "0".repeat(63) + "2",
  });
  await assert.rejects(prepareRewardFunding(wallet(), treasury, nominee, 1n), /Owner/);
  await assert.rejects(prepareRewardFunding(wallet(), treasury, owner, 4n), /balance/);
  const removal = await prepareSequencerAdministration(wallet(), hub, owner, 0n, "remove");
  assert.equal(removal.shortfallGwei, 1n);
  assert.equal(removal.transaction.data, "0xb35ed8f2" + "0".repeat(64));
});

test("deposit displays distinguish queued, direct refund, Treasury and independent creation refunds", async () => {
  const read = (kind: Hex, phase: string, status: Hex | null, depositStatus?: Hex) =>
    getDepositStatus(
      createPublicClient({
        transport: custom({
          async request({ method, params }) {
            assert.equal(method, "metis_getRequest");
            assert.deepEqual(params, ["0x11", "0x8"]);
            return {
              Sequence: "0x11",
              Kind: kind,
              Entity: "0x0",
              Applicant: owner,
              Recipient: nominee,
              AmountGwei: "0x3",
              phase,
              Status: status,
              depositStatus,
              keyRevealFee: { status: "0x5" },
            };
          },
        }),
      }),
      17n,
      8n,
    );
  await assert.rejects(read("0x2", "queued", null), /Expected a deposit request/);
  const queued = await read("0x0", "queued", null, "0x5");
  assert.equal(queued?.status, null);
  assert.equal(queued?.action, "topUp");
  assert.equal(queued.sequencerIndex, 0n);
  const refunded = await read("0x10", "consumed", "0x1", "0x4");
  assert.equal(refunded?.action, "topUpBid");
  assert.equal(refunded.directlyRefunded, true);
  assert.equal(refunded?.payer, owner);
  assert.ok(!("canClaimBond" in refunded));
  const pool = await read("0x1", "consumed", "0x2", "0x2");
  assert.equal(pool?.action, "fundRewardPool");
  assert.ok(!("sequencerIndex" in pool || "refund" in pool));
  const creation = await read("0x8", "consumed", "0x7", "0x3");
  assert.equal(creation?.action, "createSequencer");
  assert.equal(creation.canClaimBond, true);
  assert.equal(creation?.canClaimTip, false);
});

test("creation and governance display use the end roster and retain uint64 indices", async () => {
  const policy = await getSequencerPolicy(wallet());
  assert.deepEqual(policy.registered, [0n, maxUint64]);
  assert.deepEqual(policy.activeAtOpen, [1n]);
  assert.equal(policy.remainingSlots, 62n);
  assert.equal(policy.maturityDelaySeconds, 5n);
  assert.equal(policy.lastSequencerIndex, maxUint64);
  assert.equal(policy.indexSpaceExhausted, true);
  const update = { ...policy, family: 2n as const, minBondGwei: 200n };
  const governance = await preparePolicyUpdate(wallet(), hub, owner, update);
  assert.equal(governance.data, encodeSetParameters(2n, [200n, 200n, 1n, 1000n, 2000n]));
  await assert.rejects(
    preparePolicyUpdate(wallet(), hub, owner, { ...update, minBondGwei: 201n }),
    /recoverable/,
  );
  await assert.rejects(preparePolicyUpdate(wallet(), hub, nominee, update), /Owner/);
  const delays = await preparePolicyUpdate(wallet(), hub, owner, { family: 3n, ...policy });
  assert.equal(delays.data, encodeSetParameters(3n, [1n, 60n, 5n, 0n, 0n]));
  await assert.rejects(
    // @ts-expect-error JavaScript clients can supply an unknown family at runtime.
    preparePolicyUpdate(wallet(), hub, owner, { family: 4n, ...policy }),
    /Invalid policy family/,
  );
  assert.equal(
    previewOffer(policy, 1000n, 84n).score > previewOffer(policy, 100n, 100n).score,
    true,
  );
  const request = { caller: owner, sequencerIndex: 0n };
  const nominate = await prepareMemberRequest(wallet(), hub, {
    ...request,
    action: "nominateOwner",
    nominee,
  });
  assert.equal(nominate.data.slice(0, 10), toFunctionSelector("nominateOwner(uint64,address)"));
  await assert.rejects(
    prepareMemberRequest(wallet(), hub, {
      ...request,
      action: "configurePayout",
      beneficiary: toHex(0, { size: 20 }),
    }),
    /nonzero beneficiary/,
  );
});

test("five-slot governance uses integer scores with capped Bonds and debits the actual bid", () => {
  const policy = {
    minBondGwei: 1000n,
    maxBidGwei: 200n,
    slashGwei: 100n,
    maxBondGwei: 10000n,
    maxBondBoostBPS: 2000n,
  };
  assert.deepEqual(previewOffer(policy, 20000n, 90n), {
    effectiveBondGwei: 10000n,
    bidGwei: 90n,
    score: 9_720_000_000n,
    denominator: 90_000_000n,
  });
  assert.equal(previewOffer({ ...policy, maxBondGwei: 20000n }, 3000n, 98n).score, 19_012_000_000n);
  assert.equal(previewOffer({ ...policy, maxBondBoostBPS: 0n }, 1000n, 100n).score, 9_000_000_000n);
  assert.throws(() => encodeSetParameters(2n, [100n, 200n, 1n, 0n, 0n]), RangeError);
  assert.throws(() => encodeSetParameters(2n, [100n, 200n, 1n, 1000n, 2001n]), RangeError);
  assert.throws(() => encodeSetParameters(3n, [0n, 1n << 63n, 0n, 0n, 0n]), RangeError);
  assert.doesNotThrow(() => encodeSetParameters(3n, [maxUint64, (1n << 63n) - 1n, 0n, 0n, 0n]));
});
