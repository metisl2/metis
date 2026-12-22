import assert from "node:assert/strict";
import test from "node:test";
import {
  createPublicClient,
  custom,
  decodeAbiParameters,
  getAddress,
  maxUint64,
  maxUint256,
  parseAbiParameters,
  toHex,
  zeroAddress,
  zeroHash,
} from "viem";
import {
  getKeyRequestStatus,
  getKeyUsage,
  getKeyRevealAdmission,
  getKeyRevealFee,
  getKeyRevealDAFee,
  getPendingSequencerRotation,
  prepareCheckedKeyRevealTipIncrease,
  prepareKeyRevealFeeRefund,
  prepareKeyRevealTipIncrease,
  prepareSequencerCreation,
  prepareSequencerKeyRotation,
  prepareValidatorAppointment,
} from "./key-reveal.ts";

const hub = toHex(0x1100, { size: 20 });
const escrow = toHex(0x1101, { size: 20 });
const refund = toHex(9, { size: 20 });
const beneficiary = getAddress(toHex(10, { size: 20 }));
const keyID = toHex(11, { size: 32 });
const daFeeWei = 19_599_665_578_316_409_472n;

test("Hub fee read uses standard eth_call at a pinned execution block", async () => {
  const blockNumber = 9007n;
  const client = createPublicClient({
    transport: custom({
      async request({ method, params }) {
        assert.equal(method, "eth_call");
        assert.deepEqual(params, [{ to: hub, data: "0x9f40d57d" }, toHex(blockNumber)]);
        return toHex(daFeeWei, { size: 32 });
      },
    }),
  });
  assert.equal(await getKeyRevealDAFee(client, hub, blockNumber), daFeeWei);
});

test("KeyReveal reads retain the requested height, CommonHead and full-width quantities", async () => {
  const head = {
    H: 7,
    E: 6,
    Time: 120,
    BlockID: toHex(12, { size: 32 }),
    ConsensusRoot: toHex(15, { size: 32 }),
    ExecutionHash: toHex(16, { size: 32 }),
    ExecutionRoot: toHex(17, { size: 32 }),
  };
  const fee = {
    head,
    payer: beneficiary,
    refund,
    tipWei: 17n,
    status: 4n,
    refundableWei: 17n,
  };
  const wireFee = {
    ...fee,
    tipWei: "0x11",
    refundableWei: "0x11",
    status: "0x4",
  };
  const wireSequence = toHex(maxUint64);
  const requests = [
    { method: "metis_getKeyRevealFee", params: [wireSequence], result: wireFee },
    {
      method: "metis_getRequest",
      params: [wireSequence, "0x7"],
      result: {
        Head: head,
        ID: keyID,
        Sequence: wireSequence,
        Kind: "0x2",
        Entity: "0x0",
        rejectionReason: "NONE",
        phase: "consumed",
        Status: "0x7",
        pendingSinceH: "0x3",
        expiresAtH: "0x7",
        Applicant: beneficiary,
        Recipient: refund,
        keyRevealFee: wireFee,
      },
    },
    {
      method: "metis_getRequest",
      params: [wireSequence],
      result: { Kind: "0x2", keyRevealFee: { ...wireFee, status: "0x5", refundableWei: "0x0" } },
    },
    {
      method: "metis_getKeyUsage",
      params: [keyID, "0x7"],
      result: { head, keyId: keyID, inUse: true, role: "sequencer", sequencerIndex: "0x0" },
    },
    {
      method: "metis_getKeyRevealAdmission",
      params: [beneficiary, "0x7"],
      result: {
        head,
        creationAuthorized: true,
        pendingCreationSequence: "0x0",
        pendingValidatorSequence: wireSequence,
        pendingCount: "0x1",
      },
    },
    {
      method: "metis_getSequencer",
      params: ["0x1", "0x7"],
      result: { head, pendingKeySequence: wireSequence },
    },
    { method: "metis_getKeyRevealFee", params: ["0x0", "0x0"], result: null },
    { method: "metis_getRequest", params: ["0x0"], result: null },
    { method: "metis_getSequencer", params: ["0x0"], result: null },
  ];
  const client = createPublicClient({
    transport: custom({
      async request({ method, params }) {
        const expected = requests.shift();
        assert.ok(expected);
        assert.deepEqual({ method, params }, { method: expected.method, params: expected.params });
        return expected.result;
      },
    }),
  });
  assert.deepEqual(await getKeyRevealFee(client, maxUint64), fee);
  assert.deepEqual(await getKeyRequestStatus(client, maxUint64, 7n), {
    head,
    id: keyID,
    sequence: maxUint64,
    kind: 2n,
    entity: 0n,
    rejectionReason: "NONE",
    sequencerIndex: null,
    depositStatus: null,
    canClaimBond: false,
    canClaimTip: false,
    phase: "consumed",
    status: 7n,
    pendingSinceH: 3n,
    expiresAtH: 7n,
    awaitingExpiryCleanup: false,
    applicant: beneficiary,
    recipient: refund,
    pendingKeyId: undefined,
    keyRevealFee: fee,
  });
  assert.equal((await getKeyUsage(client, keyID, 7n)).sequencerIndex, 0n);
  await assert.rejects(getKeyUsage(client, zeroHash), /nonzero/);
  assert.deepEqual(await getKeyRevealAdmission(client, beneficiary, 7n), {
    head,
    creationAuthorized: true,
    pendingCreationSequence: 0n,
    pendingValidatorSequence: maxUint64,
    pendingCount: 1n,
  });
  assert.deepEqual(await getPendingSequencerRotation(client, 1n, 7n), {
    head,
    pendingKeySequence: maxUint64,
  });
  assert.equal(await getKeyRevealFee(client, 0n, 0n), null);
  assert.equal(await getKeyRequestStatus(client, 0n), null);
  assert.equal(await getPendingSequencerRotation(client, 0n), null);
  assert.equal(requests.length, 0);
});

test("create, rotate and appoint encode their payable ABI with separate Gwei bond and Wei fee", () => {
  const tipWei = 17n;
  const bondGwei = 3n;
  const fixtures = [
    {
      tx: prepareSequencerCreation(hub, { daFeeWei, refund, beneficiary, keyID, bondGwei, tipWei }),
      to: hub,
      value: 3_000_000_000n + daFeeWei + tipWei,
      selector: "0xe8accf44",
      layout: "address,uint64,(bytes32,address,uint256)",
      args: [beneficiary, bondGwei, [keyID, refund, tipWei]],
    },
    {
      tx: prepareSequencerKeyRotation(hub, { daFeeWei, keyID, refund, sequencerIndex: 7n, tipWei }),
      to: hub,
      value: daFeeWei + tipWei,
      selector: "0xe8101033",
      layout: "uint64,(bytes32,address,uint256)",
      args: [7n, [keyID, refund, tipWei]],
    },
    {
      tx: prepareValidatorAppointment(hub, { daFeeWei, beneficiary, refund, keyID }),
      to: hub,
      value: daFeeWei,
      selector: "0x2d3262c5",
      layout: "address,(bytes32,address,uint256)",
      args: [beneficiary, [keyID, refund, 0n]],
    },
  ];
  for (const { tx, to, value, selector, layout, args } of fixtures) {
    assert.equal(tx.to, to);
    assert.equal(tx.value, value);
    assert.equal(tx.data.slice(0, 10), selector);
    assert.deepEqual(
      decodeAbiParameters(parseAbiParameters(layout), `0x${tx.data.slice(10)}`),
      args,
    );
  }
});

test("add tip and claim a fee refund retain the full uint64 sequence", () => {
  const suffix = toHex(maxUint64, { size: 32 }).slice(2);
  assert.deepEqual(prepareKeyRevealTipIncrease(escrow, maxUint64, 1n), {
    to: escrow,
    value: 1n,
    data: `0x224905c6${suffix}`,
  });
  assert.deepEqual(prepareKeyRevealFeeRefund(escrow, maxUint64), {
    to: escrow,
    value: 0n,
    data: `0x8d3672fe${suffix}`,
  });
});

test("transaction builders reject impossible amounts before signing", () => {
  assert.throws(
    () =>
      prepareSequencerCreation(hub, {
        daFeeWei,
        refund,
        beneficiary,
        keyID,
        bondGwei: maxUint64 + 1n,
      }),
    /whole-Gwei bond/,
  );
  assert.throws(
    () =>
      prepareSequencerKeyRotation(hub, {
        daFeeWei,
        keyID,
        refund,
        sequencerIndex: 1n,
        tipWei: maxUint256,
      }),
    /payment in Wei/,
  );
  assert.throws(
    () => prepareValidatorAppointment(hub, { daFeeWei, beneficiary, refund, keyID: zeroHash }),
    /nonzero KeyID/,
  );
  assert.throws(
    () =>
      prepareSequencerKeyRotation(hub, {
        daFeeWei,
        keyID,
        refund: zeroAddress,
        sequencerIndex: 1n,
      }),
    /nonzero refund/,
  );
  assert.throws(() => prepareKeyRevealTipIncrease(escrow, 1n, 0n), /positive KeyReveal tip/);
  assert.throws(() => prepareKeyRevealFeeRefund(escrow, 0n), /positive request sequence/);
});

test("Tip precheck pins fee and deadline reads to the same full-width CommonHead", async () => {
  const height = maxUint64 - 3n;
  const head = { H: Number(height), E: 6, BlockID: keyID };
  const sequence = maxUint64;
  const pinned = [toHex(sequence), toHex(height)];
  const tx = prepareKeyRevealTipIncrease(escrow, sequence, 7n);
  for (const sample of [
    { status: "0x1", deadline: undefined, cleanup: false, error: undefined },
    { status: "0x2", deadline: height + 2n, cleanup: false, error: undefined },
    {
      status: "0x1",
      deadline: undefined,
      cleanup: false,
      error: /fee unavailable/,
      mismatchedFeeHead: true,
    },
    {
      status: "0x2",
      deadline: height + 2n,
      cleanup: false,
      error: /deadline unavailable/,
      mismatchedRequestHead: true,
    },
    { status: "0x2", deadline: height + 1n, cleanup: false, error: /deadline/ },
    { status: "0x2", deadline: height, cleanup: true, error: /deadline/ },
    { status: "0x2", deadline: undefined, cleanup: false, error: /unavailable/ },
    { status: "0x4", deadline: undefined, cleanup: false, error: /cannot accept/ },
    { status: "0x0", deadline: undefined, cleanup: false, error: /cannot accept/ },
    { status: null, deadline: undefined, cleanup: false, error: /unavailable/ },
  ]) {
    const otherHead = { ...head, BlockID: zeroHash };
    const client = createPublicClient({
      transport: custom({
        async request({ method, params }) {
          if (method === "metis_getCommonHead") return { ...head, height: toHex(height) };
          assert.deepEqual(params, pinned);
          if (method === "metis_getKeyRevealFee") {
            if (sample.status === null) return null;
            return {
              head: sample.mismatchedFeeHead ? otherHead : head,
              status: sample.status,
              tipWei: "0x2",
              refundableWei: "0x0",
            };
          }
          assert.equal(method, "metis_getRequest");
          assert.equal(sample.status, "0x2");
          return {
            Head: sample.mismatchedRequestHead ? otherHead : head,
            Sequence: toHex(sequence),
            Kind: "0xc",
            Entity: "0x0",
            rejectionReason: "NONE",
            phase: "consumed",
            Status: "0x5",
            pendingKeyId: keyID,
            pendingSinceH: toHex(height - 1n),
            expiresAtH: sample.deadline === undefined ? undefined : toHex(sample.deadline),
            awaitingExpiryCleanup: sample.cleanup,
          };
        },
      }),
    });
    const prepared = prepareCheckedKeyRevealTipIncrease(client, escrow, sequence, 7n);
    if (sample.error) await assert.rejects(prepared, sample.error);
    else assert.deepEqual(await prepared, tx);
  }
});
