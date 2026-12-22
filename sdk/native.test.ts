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
  type Log,
  toEventSelector,
  pad,
} from "viem";
import { encodeAuctionParameters, encodeRewardParameters } from "./execution.ts";
import { prepareSequencerKeyRotation } from "./key-reveal.ts";
import {
  getDepositStatus,
  queuedRequests,
  getSequencerPolicy,
  preflightKeyRequest,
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
const head = { H: 10, E: 9, BlockID: toHex(42, { size: 32 }) };
const key = toHex(99, { size: 32 });
function wallet(
  lastRequest = 7n,
  exiting = false,
  options: {
    role?: "validator" | "sequencer";
    changed?: boolean | "once";
    authorized?: boolean;
    pending?: bigint;
    queued?: bigint;
    fresh?: boolean;
    queueHead?: Partial<typeof head>;
    commonHeight?: Hex;
  } = {},
) {
  let moved = false;
  let pinned = false;
  const successor = { ...head, H: 11, E: 10, BlockID: toHex(43, { size: 32 }) };
  return createPublicClient({
    transport: custom({
      async request({ method, params }) {
        const installed = moved ? successor : head;
        if (method === "metis_getKeyRevealAdmission") {
          pinned = true;
          return {
            head: installed,
            creationAuthorized: options.authorized ?? true,
            pendingCreationSequence: "0x0",
            pendingValidatorSequence: "0x0",
            pendingCount: toHex(options.pending ?? 0n),
          };
        }
        if (method === "metis_getKeyUsage") {
          assert.deepEqual(params, [key, toHex(installed.H)]);
          return {
            head: installed,
            keyId: key,
            inUse: !!options.role,
            role: options.role ?? null,
            sequencerIndex: options.role === "sequencer" ? "0x0" : null,
          };
        }
        if (method === "metis_getRequestQueue") {
          assert.deepEqual(params, [toHex(installed.H)]);
          return {
            Head: { ...installed, ...options.queueHead },
            Owner: owner,
            Hub: hub,
            Allocated: toHex(options.queued ?? 0n),
            Exported: "0x0",
          };
        }
        if (method === "metis_getCommonHead") {
          if (options.changed === "once") moved = true;
          const current = options.changed ? successor : head;
          return { ...current, height: options.commonHeight ?? toHex(current.H) };
        }
        if (method === "eth_blockNumber") return "0x9";
        if (method === "metis_getNativeConfig") {
          assert.deepEqual(params, pinned ? [toHex(installed.H)] : []);
          return {
            Head: installed,
            minBondGwei: "0x64",
            maxBidGwei: "0xc8",
            slashBPS: "0x1",
            maxBondGwei: "0x3e8",
            maxBondBoostBPS: "0x7d0",
            FixedRewardGwei: "0x1",
            jailSeconds: "0x3c",
            MaturityDelaySeconds: "0x5",
            maxSequencers: "0x40",
            lastSequencerIndex: options.fresh ? null : toHex(maxUint64),
            registeredSequencerIndices: options.fresh ? [] : ["0x0", toHex(maxUint64)],
            activeSequencerIndices: options.fresh ? [] : ["0x1"],
            productionSource: options.fresh ? "validator" : "auction",
            winningSequencerIndex: options.fresh ? null : "0x1",
            auctionId: options.fresh ? null : toHex(1, { size: 32 }),
            auctionHeight: options.fresh ? null : toHex(installed.H),
            executionTime: "0x22",
            openTime: "0x21",
            protocolVersion: "0x1",
          };
        }
        if (method === "metis_getSequencer") {
          assert.equal(params[1], "0xa");
          assert.ok(params[0] === "0x0" || params[0] === toHex(maxUint64));
          return {
            head,
            pendingKeySequence: "0x0",
            owner,
            activeGwei: params[0] === "0x0" ? "0x63" : "0xc8",
            registered: true,
            permission: true,
            slashRestricted: false,
            jailUntil: "0xff",
          };
        }
        assert.equal(params[1], toHex(installed.E));
        if (method === "eth_getBalance") return toHex(3_000_000_000n);
        assert.equal(method, "eth_call");
        const data: Hex = params[0].data;
        switch (data.slice(0, 10)) {
          case toFunctionSelector("keyRevealDAFee()"):
            return toHex(11n, { size: 32 });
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
    sequencerIndex: 0n,
    keyID: toHex(1, { size: 32 }),
    refund: owner,
    daFeeWei: 1n,
  });
  assert.equal(key.data.slice(10, 74), "0".repeat(64));
});

test("receipts preserve all Hub sequences in log order and exclude other emitters", () => {
  const log = (address: Hex, sequence: bigint, applicant: Hex, kind: number): Log => ({
    blockHash: null,
    blockNumber: null,
    transactionHash: null,
    transactionIndex: null,
    logIndex: null,
    removed: false,
    address,
    data: "0x",
    topics: [
      toEventSelector("RequestQueued(uint64,address,uint8)"),
      toHex(sequence, { size: 32 }),
      pad(applicant),
      toHex(kind, { size: 32 }),
    ],
  });
  assert.deepEqual(
    queuedRequests(hub, [
      log(hub, maxUint64 - 1n, owner, 0),
      log(treasury, 1n, owner, 2),
      log(hub, maxUint64, nominee, 12),
    ]),
    [
      { sequence: maxUint64 - 1n, applicant: owner, kind: 0 },
      { sequence: maxUint64, applicant: nominee, kind: 12 },
    ],
  );
});

test("exiting members retain both withdrawal paths but cannot exit twice", async () => {
  const member = { caller: owner, sequencerIndex: 0n };
  const exit = { ...member, action: "exitSequencer" as const };
  const exiting = wallet(7n, true);
  assert.equal(
    (await prepareMemberRequest(wallet(), hub, exit)).data,
    toFunctionSelector("exitSequencer(uint64)") + "0".repeat(64),
  );
  await assert.rejects(prepareMemberRequest(exiting, hub, exit), /Exiting/);
  for (const action of ["withdrawBond", "withdrawBidBalance"] as const) {
    const input = { ...member, action, recipient: nominee, amountGwei: maxUint64 };
    assert.deepEqual(await prepareMemberRequest(exiting, hub, input), {
      to: hub,
      value: 0n,
      data:
        toFunctionSelector(action + "(uint64,address,uint64)") +
        encodeAbiParameters(parseAbiParameters("uint64,address,uint64"), [
          0n,
          nominee,
          maxUint64,
        ]).slice(2),
    });
    await assert.rejects(
      prepareMemberRequest(exiting, hub, { ...input, amountGwei: 0n }),
      RangeError,
    );
    await assert.rejects(
      prepareMemberRequest(exiting, hub, { ...input, recipient: toHex(0, { size: 20 }) }),
      /recipient/,
    );
  }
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
  const read = (
    kind: Hex,
    phase: string,
    status: Hex | null,
    depositStatus?: Hex,
    paidLater = false,
  ) =>
    getDepositStatus(
      createPublicClient({
        transport: custom({
          async request({ method, params }) {
            assert.equal(method, "metis_getRequest");
            if (params.length === 1) {
              assert.equal(kind, "0x8");
              assert.deepEqual(params, ["0x11"]);
              return {
                Kind: kind,
                depositStatus: paidLater ? "0x4" : depositStatus,
                keyRevealFee: { status: paidLater ? "0x4" : "0x5" },
              };
            }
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
              rejectionReason:
                phase === "queued"
                  ? null
                  : kind === "0x8" && status === "0x1"
                    ? "KEY_IN_USE"
                    : "NONE",
              depositStatus,
              keyRevealFee: { status: paidLater ? "0x4" : "0x5" },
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
  const rejected = await read("0x8", "consumed", "0x1", "0x3");
  assert.equal(rejected?.action, "createSequencer");
  assert.equal(rejected.rejectionReason, "KEY_IN_USE");
  assert.equal(rejected.sequencerIndex, null);
  assert.equal(rejected.canClaimBond, true);
  assert.equal(rejected.canClaimTip, false);
  const historical = await read("0x8", "consumed", "0x1", "0x3", true);
  assert.equal(historical?.action, "createSequencer");
  assert.equal(historical.depositStatus, 3n);
  assert.equal(historical.rejectionReason, "KEY_IN_USE");
  assert.equal(historical.canClaimBond, false);
  assert.equal(historical.canClaimTip, true);
  const paid = await read("0x8", "consumed", "0x1", "0x4");
  assert.equal(paid?.action, "createSequencer");
  assert.equal(paid.canClaimBond, false);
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
  assert.equal(policy.withdrawalDelaySeconds, 5n);
  assert.equal(policy.lastSequencerIndex, maxUint64);
  assert.equal(policy.indexSpaceExhausted, true);
  const update = { ...policy, action: "proposeAuctionParameters" as const, minBondGwei: 200n };
  const empty = wallet(7n, false, { fresh: true });
  const fullSlash = await preparePolicyUpdate(empty, hub, owner, { ...update, slashBPS: 10_000n });
  assert.equal(fullSlash.data, encodeAuctionParameters({ ...update, slashBPS: 10_000n }));
  await assert.rejects(
    preparePolicyUpdate(empty, hub, owner, { ...update, slashBPS: 10_001n }),
    RangeError,
  );
  const governance = await preparePolicyUpdate(wallet(), hub, owner, update);
  assert.equal(
    governance.data,
    toFunctionSelector("proposeAuctionParameters((uint64,uint64,uint64,uint64,uint64))") +
      encodeAbiParameters(parseAbiParameters("uint64,uint64,uint64,uint64,uint64"), [
        200n,
        200n,
        1n,
        1000n,
        2000n,
      ]).slice(2),
  );
  await assert.rejects(
    preparePolicyUpdate(wallet(), hub, owner, { ...update, minBondGwei: 201n }),
    /recoverable/,
  );
  await assert.rejects(preparePolicyUpdate(wallet(), hub, nominee, update), /Owner/);
  const delays = await preparePolicyUpdate(wallet(), hub, owner, {
    action: "proposeRewardParameters",
    ...policy,
  });
  assert.equal(
    delays.data,
    toFunctionSelector("proposeRewardParameters((uint64,uint64,uint64))") +
      encodeAbiParameters(parseAbiParameters("uint64,uint64,uint64"), [1n, 60n, 5n]).slice(2),
  );
  await assert.rejects(
    // @ts-expect-error JavaScript clients can supply an unknown action at runtime.
    preparePolicyUpdate(wallet(), hub, owner, { action: "unknown", ...policy }),
    /Invalid policy action/,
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

test("auction governance uses integer scores with capped Bonds and debits the actual bid", () => {
  const policy = {
    minBondGwei: 1000n,
    maxBidGwei: 200n,
    slashBPS: 100n,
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
  assert.throws(() => encodeAuctionParameters({ ...policy, maxBondGwei: 0n }), RangeError);
  assert.throws(() => encodeAuctionParameters({ ...policy, maxBondBoostBPS: 2001n }), RangeError);
  assert.throws(
    () =>
      encodeRewardParameters({
        fixedRewardGwei: 0n,
        jailSeconds: 1n << 63n,
        withdrawalDelaySeconds: 0n,
      }),
    RangeError,
  );
  assert.doesNotThrow(() =>
    encodeRewardParameters({
      fixedRewardGwei: maxUint64,
      jailSeconds: (1n << 63n) - 1n,
      withdrawalDelaySeconds: 0n,
    }),
  );
});

test("Key preflight uses one installed H/E, including the first creation and the reserved queue", async () => {
  const create = { kind: "create", bondGwei: 100n } as const;
  const rotate = { kind: "rotate", sequencerIndex: 0n } as const;
  const check = (
    client: ReturnType<typeof wallet>,
    action: Parameters<typeof preflightKeyRequest>[4],
  ) => preflightKeyRequest(client, hub, owner, key, action);
  assert.equal(
    (await check(wallet(7n, false, { fresh: true, queued: 119n }), create)).daFeeWei,
    11n,
  );
  await assert.rejects(check(wallet(), create), /INDEX_EXHAUSTED/);
  await assert.rejects(
    check(wallet(7n, false, { fresh: true, authorized: false }), create),
    /authorization/,
  );
  await assert.rejects(
    check(wallet(7n, false, { fresh: true, queued: 120n }), create),
    /queue full/,
  );
  await assert.rejects(
    check(wallet(7n, false, { fresh: true }), { ...create, bondGwei: 99n }),
    /Bond/,
  );
  const refreshed = await check(wallet(7n, false, { fresh: true, changed: "once" }), create);
  assert.equal(refreshed.admission.head.H, 11);
  assert.equal(refreshed.admission.head.E, 10);
  for (const queueHead of [{ H: 9 }, { E: 8 }, { BlockID: toHex(43, { size: 32 }) }]) {
    await assert.rejects(
      check(wallet(7n, false, { fresh: true, queueHead }), create),
      /Inconsistent pinned preflight/,
    );
  }
  await assert.rejects(
    check(wallet(7n, false, { fresh: true, commonHeight: "0x9" }), create),
    /CommonHead height/,
  );
  await assert.rejects(
    check(wallet(7n, false, { fresh: true, changed: true }), create),
    /CommonHead changed/,
  );
  await assert.rejects(check(wallet(7n, false, { role: "sequencer" }), rotate), /KEY_IN_USE/);
  await assert.rejects(check(wallet(7n, true), rotate), /Owner/);
  await assert.rejects(check(wallet(8n), rotate), /Pending member/);
  await assert.rejects(check(wallet(7n, false, { pending: 64n }), rotate), /PENDING_KEY_FULL/);
  assert.equal(
    (
      await check(wallet(7n, false, { role: "validator", queued: 127n, pending: 64n }), {
        kind: "appoint",
      })
    ).beneficiaryOnly,
    true,
  );
});
