import {
  encodeFunctionData,
  maxUint64,
  maxUint256,
  parseAbi,
  parseAbiItem,
  toHex,
  zeroAddress,
  zeroHash,
  type Address,
  type Hash,
  type Hex,
  type PublicClient,
} from "viem";

const hubABI = parseAbi([
  "function setSequencerKey(uint64 entity,bytes32 keyID,uint256 tip) payable returns (uint64 sequence)",
  "function appointValidator(address beneficiary,bytes32 keyID,uint256 tip) payable returns (uint64 sequence)",
  "function cancelKeyRequest(uint64 targetSequence) returns (uint64 sequence)",
]);
const escrowABI = parseAbi([
  "function createSequencer(address refund,address beneficiary,bytes32 keyID,uint64 bondGwei,uint256 tip) payable returns (uint64 sequence)",
  "function increaseKeyRevealTip(uint64 sequence) payable",
  "function claimKeyRevealFeeRefund(uint64 sequence)",
]);

export const keyRevealFeeLocked = parseAbiItem(
  "event KeyRevealFeeLocked(uint64 indexed sequence,address indexed payer,address indexed refund,uint256 daFee,uint256 tip)",
);

type KeyRevealQuoteSchema = {
  Method: "metis_getKeyRevealQuote";
  Parameters: [];
  ReturnType: {
    parentBlockId: Hash;
    height: Hex;
    protocolProfile: Hash;
    executionProfile: Hash;
    keyRevealDAGas: Hex;
    daGasPrice: Hex;
    keyRevealDAFeeWei: Hex;
  } | null;
};

export type KeyRevealQuote = {
  parentBlockId: Hash;
  height: bigint;
  protocolProfile: Hash;
  executionProfile: Hash;
  keyRevealDAGas: bigint;
  daGasPrice: bigint;
  keyRevealDAFeeWei: bigint;
};

/** Quote the next NORMAL from the node's installed CommonHead. Requote if the parent changes. */
export async function getKeyRevealQuote(client: PublicClient): Promise<KeyRevealQuote> {
  const quote = await client.request<KeyRevealQuoteSchema>({
    method: "metis_getKeyRevealQuote",
    params: [],
  });
  if (!quote) throw Error("KeyReveal quote unavailable");
  return {
    ...quote,
    height: BigInt(quote.height),
    keyRevealDAGas: BigInt(quote.keyRevealDAGas),
    daGasPrice: BigInt(quote.daGasPrice),
    keyRevealDAFeeWei: BigInt(quote.keyRevealDAFeeWei),
  };
}

type CommonHead = {
  H: number;
  E: number;
  Time: number;
  BlockID: Hash;
  ConsensusRoot: Hash;
  ExecutionHash: Hash;
  ExecutionRoot: Hash;
};

type KeyRevealFeeResult = {
  head: CommonHead;
  payer: Address;
  refund: Address;
  daFeeWei: Hex;
  tipWei: Hex;
  status: Hex;
};

type KeyRevealAdmissionResult = {
  head: CommonHead;
  creationAuthorized: boolean;
  pendingCreationSequence: Hex;
  pendingValidatorSequence: Hex;
  pendingCount: Hex;
};

type KeyRequestResult = {
  Head: CommonHead;
  ID: Hash;
  Sequence: Hex;
  Kind: Hex;
  Status: Hex;
  Applicant: Address;
  Recipient: Address;
  pendingKeyId?: Hash;
  keyRevealFee?: KeyRevealFeeResult;
};

type KeyRevealReadSchema =
  | {
      Method: "metis_getKeyRevealFee";
      Parameters: [Hex, Hex?];
      ReturnType: KeyRevealFeeResult | null;
    }
  | {
      Method: "metis_getKeyRevealAdmission";
      Parameters: [Address, Hex?];
      ReturnType: KeyRevealAdmissionResult;
    }
  | { Method: "metis_getRequest"; Parameters: [Hex, Hex?]; ReturnType: KeyRequestResult | null }
  | {
      Method: "metis_getSequencer";
      Parameters: [Hex, Hex?];
      ReturnType: { head: CommonHead; pendingKeySequence: Hex } | null;
    };

type KeyRevealRead<Method extends KeyRevealReadSchema["Method"]> = Extract<
  KeyRevealReadSchema,
  { Method: Method }
>;

function decodeKeyRevealFee(fee: KeyRevealFeeResult) {
  return {
    ...fee,
    daFeeWei: BigInt(fee.daFeeWei),
    tipWei: BigInt(fee.tipWei),
    status: BigInt(fee.status),
  };
}

/** Read the fee even if the request is still queued in the Hub. */
export async function getKeyRevealFee(client: PublicClient, sequence: bigint, height?: bigint) {
  const fee = await client.request<KeyRevealRead<"metis_getKeyRevealFee">>({
    method: "metis_getKeyRevealFee",
    params: height === undefined ? [toHex(sequence)] : [toHex(sequence), toHex(height)],
  });
  return fee && decodeKeyRevealFee(fee);
}

/** Read the request's CL disposition and the associated EL fee at the same CommonHead. */
export async function getKeyRequestStatus(client: PublicClient, sequence: bigint, height?: bigint) {
  const request = await client.request<KeyRevealRead<"metis_getRequest">>({
    method: "metis_getRequest",
    params: height === undefined ? [toHex(sequence)] : [toHex(sequence), toHex(height)],
  });
  if (!request) return null;
  return {
    head: request.Head,
    id: request.ID,
    sequence: BigInt(request.Sequence),
    kind: BigInt(request.Kind),
    status: BigInt(request.Status),
    applicant: request.Applicant,
    recipient: request.Recipient,
    pendingKeyId: request.pendingKeyId,
    keyRevealFee: request.keyRevealFee && decodeKeyRevealFee(request.keyRevealFee),
  };
}

export async function getKeyRevealAdmission(
  client: PublicClient,
  applicant: Address,
  height?: bigint,
) {
  const admission = await client.request<KeyRevealRead<"metis_getKeyRevealAdmission">>({
    method: "metis_getKeyRevealAdmission",
    params: height === undefined ? [applicant] : [applicant, toHex(height)],
  });
  return {
    ...admission,
    pendingCreationSequence: BigInt(admission.pendingCreationSequence),
    pendingValidatorSequence: BigInt(admission.pendingValidatorSequence),
    pendingCount: BigInt(admission.pendingCount),
  };
}

export async function getPendingSequencerRotation(
  client: PublicClient,
  index: bigint,
  height?: bigint,
) {
  const sequencer = await client.request<KeyRevealRead<"metis_getSequencer">>({
    method: "metis_getSequencer",
    params: height === undefined ? [toHex(index)] : [toHex(index), toHex(height)],
  });
  return (
    sequencer && { head: sequencer.head, pendingKeySequence: BigInt(sequencer.pendingKeySequence) }
  );
}

type KeyRevealPayment = { quote: KeyRevealQuote; tipWei?: bigint; keyID: Hash };
type KeyRevealTransaction = { to: Address; data: Hex; value: bigint };

function keyRevealValue(quote: KeyRevealQuote, keyID: Hash, tipWei: bigint, bondWei = 0n) {
  const value = quote.keyRevealDAFeeWei + tipWei + bondWei;
  if (keyID === zeroHash) throw Error("nonzero KeyID required");
  if (quote.keyRevealDAFeeWei < 0n || tipWei < 0n || value > maxUint256)
    throw Error("invalid KeyReveal payment in Wei");
  return value;
}

export function prepareSequencerCreation(
  escrow: Address,
  {
    quote,
    tipWei = 0n,
    keyID,
    refund,
    beneficiary,
    bondGwei,
  }: KeyRevealPayment & {
    refund: Address;
    beneficiary: Address;
    bondGwei: bigint;
  },
): KeyRevealTransaction {
  if (bondGwei <= 0n || bondGwei > maxUint64) throw Error("invalid whole-Gwei bond");
  if (refund === zeroAddress || beneficiary === zeroAddress)
    throw Error("nonzero refund and beneficiary required");
  return {
    to: escrow,
    value: keyRevealValue(quote, keyID, tipWei, bondGwei * 1_000_000_000n),
    data: encodeFunctionData({
      abi: escrowABI,
      functionName: "createSequencer",
      args: [refund, beneficiary, keyID, bondGwei, tipWei],
    }),
  };
}

export function prepareSequencerKeyRotation(
  hub: Address,
  { quote, tipWei = 0n, keyID, entity }: KeyRevealPayment & { entity: bigint },
): KeyRevealTransaction {
  if (entity <= 0n) throw Error("positive Sequencer index required");
  return {
    to: hub,
    value: keyRevealValue(quote, keyID, tipWei),
    data: encodeFunctionData({
      abi: hubABI,
      functionName: "setSequencerKey",
      args: [entity, keyID, tipWei],
    }),
  };
}

export function prepareValidatorAppointment(
  hub: Address,
  { quote, tipWei = 0n, keyID, beneficiary }: KeyRevealPayment & { beneficiary: Address },
): KeyRevealTransaction {
  if (beneficiary === zeroAddress) throw Error("nonzero beneficiary required");
  return {
    to: hub,
    value: keyRevealValue(quote, keyID, tipWei),
    data: encodeFunctionData({
      abi: hubABI,
      functionName: "appointValidator",
      args: [beneficiary, keyID, tipWei],
    }),
  };
}

export function prepareKeyRequestCancellation(
  hub: Address,
  sequence: bigint,
): KeyRevealTransaction {
  if (sequence <= 0n) throw Error("positive request sequence required");
  return {
    to: hub,
    value: 0n,
    data: encodeFunctionData({ abi: hubABI, functionName: "cancelKeyRequest", args: [sequence] }),
  };
}

export function prepareKeyRevealTipIncrease(
  escrow: Address,
  sequence: bigint,
  amountWei: bigint,
): KeyRevealTransaction {
  if (sequence <= 0n) throw Error("positive request sequence required");
  if (amountWei <= 0n || amountWei > maxUint256)
    throw Error("positive KeyReveal tip in Wei required");
  return {
    to: escrow,
    value: amountWei,
    data: encodeFunctionData({
      abi: escrowABI,
      functionName: "increaseKeyRevealTip",
      args: [sequence],
    }),
  };
}

export function prepareKeyRevealFeeRefund(escrow: Address, sequence: bigint): KeyRevealTransaction {
  if (sequence <= 0n) throw Error("positive request sequence required");
  return {
    to: escrow,
    value: 0n,
    data: encodeFunctionData({
      abi: escrowABI,
      functionName: "claimKeyRevealFeeRefund",
      args: [sequence],
    }),
  };
}
