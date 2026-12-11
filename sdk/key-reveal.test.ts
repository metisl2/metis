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
  zeroHash,
} from "viem";
import {
  getKeyRequestStatus,
  getKeyRevealAdmission,
  getKeyRevealFee,
  getKeyRevealQuote,
  getPendingSequencerRotation,
  prepareKeyRequestCancellation,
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
const quote = {
  parentBlockId: toHex(12, { size: 32 }),
  protocolProfile: toHex(13, { size: 32 }),
  executionProfile: toHex(14, { size: 32 }),
  height: 9_007_199_254_740_995n,
  daGasPrice: 9_007_199_254_740_997n,
  keyRevealDAGas: 2176n,
  keyRevealDAFeeWei: 19_599_665_578_316_409_472n,
};

test("next NORMAL quote retains the precise parent, Profiles and Wei quantities", async () => {
  let available = true;
  const client = createPublicClient({
    transport: custom({
      async request({ method, params }) {
        assert.equal(method, "metis_getKeyRevealQuote");
        assert.deepEqual(params ?? [], []);
        return available
          ? {
              ...quote,
              height: toHex(quote.height),
              daGasPrice: toHex(quote.daGasPrice),
              keyRevealDAGas: toHex(quote.keyRevealDAGas),
              keyRevealDAFeeWei: toHex(quote.keyRevealDAFeeWei),
            }
          : null;
      },
    }),
  });
  assert.deepEqual(await getKeyRevealQuote(client), quote);
  available = false;
  await assert.rejects(getKeyRevealQuote(client), /quote unavailable/);
});

test("KeyReveal reads retain the requested height, CommonHead and full-width quantities", async () => {
  const head = {
    H: 7,
    E: 6,
    Time: 120,
    BlockID: quote.parentBlockId,
    ConsensusRoot: toHex(15, { size: 32 }),
    ExecutionHash: toHex(16, { size: 32 }),
    ExecutionRoot: toHex(17, { size: 32 }),
  };
  const fee = {
    head,
    payer: beneficiary,
    refund,
    daFeeWei: quote.keyRevealDAFeeWei,
    tipWei: 17n,
    status: 3n,
  };
  const wireFee = { ...fee, daFeeWei: toHex(fee.daFeeWei), tipWei: "0x11", status: "0x3" };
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
        Status: "0x6",
        Applicant: beneficiary,
        Recipient: refund,
        keyRevealFee: wireFee,
      },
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
    status: 6n,
    applicant: beneficiary,
    recipient: refund,
    pendingKeyId: undefined,
    keyRevealFee: fee,
  });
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
      tx: prepareSequencerCreation(escrow, { quote, refund, beneficiary, keyID, bondGwei, tipWei }),
      to: escrow,
      value: 3_000_000_000n + quote.keyRevealDAFeeWei + tipWei,
      selector: "0x9b9d012a",
      layout: "address,address,bytes32,uint64,uint256",
      args: [refund, beneficiary, keyID, bondGwei, tipWei],
    },
    {
      tx: prepareSequencerKeyRotation(hub, { quote, keyID, entity: 7n, tipWei }),
      to: hub,
      value: quote.keyRevealDAFeeWei + tipWei,
      selector: "0x66f36aaf",
      layout: "uint64,bytes32,uint256",
      args: [7n, keyID, tipWei],
    },
    {
      tx: prepareValidatorAppointment(hub, { quote, beneficiary, keyID }),
      to: hub,
      value: quote.keyRevealDAFeeWei,
      selector: "0x5ad67ed9",
      layout: "address,bytes32,uint256",
      args: [beneficiary, keyID, 0n],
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

test("cancel, add tip and claim a fee refund retain the full uint64 sequence", () => {
  const suffix = toHex(maxUint64, { size: 32 }).slice(2);
  assert.deepEqual(prepareKeyRequestCancellation(hub, maxUint64), {
    to: hub,
    value: 0n,
    data: `0xc799744b${suffix}`,
  });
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
      prepareSequencerCreation(escrow, {
        quote,
        refund,
        beneficiary,
        keyID,
        bondGwei: maxUint64 + 1n,
      }),
    /whole-Gwei bond/,
  );
  assert.throws(
    () => prepareSequencerKeyRotation(hub, { quote, keyID, entity: 1n, tipWei: maxUint256 }),
    /payment in Wei/,
  );
  assert.throws(
    () => prepareValidatorAppointment(hub, { quote, beneficiary, keyID: zeroHash }),
    /nonzero KeyID/,
  );
  assert.throws(() => prepareKeyRevealTipIncrease(escrow, 1n, 0n), /positive KeyReveal tip/);
  assert.throws(() => prepareKeyRevealFeeRefund(escrow, 0n), /positive request sequence/);
});
