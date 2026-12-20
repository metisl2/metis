import {
  encodeFunctionData,
  isHash,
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
  "function keyRevealDAFee() view returns (uint256)",
  "function createSequencer(address refund,address beneficiary,bytes32 keyID,uint64 bondGwei,uint256 tip) payable returns (uint64 sequence)",
  "function setSequencerKey(uint64 entity,bytes32 keyID,address refund,uint256 tip) payable returns (uint64 sequence)",
  "function appointValidator(address beneficiary,bytes32 keyID,address refund,uint256 tip) payable returns (uint64 sequence)",
]);
const escrowABI = parseAbi([
  "function increaseKeyRevealTip(uint64 sequence) payable",
  "function claimKeyRevealFeeRefund(uint64 sequence)",
]);

export const keyRevealFeeSubmitted = parseAbiItem(
  "event KeyRevealFeeSubmitted(uint64 indexed sequence,address indexed payer,address indexed refund,uint256 daFee,uint256 tip)",
);

/** Read the Hub fee at an execution block. Read it again before signing a submission. */
export async function getKeyRevealDAFee(client: PublicClient, hub: Address, blockNumber?: bigint) {
  return client.readContract({
    address: hub,
    abi: hubABI,
    functionName: "keyRevealDAFee",
    blockNumber,
  });
}

export const KeyRevealFeeStatus = {
  Missing: 0n,
  PendingAdmission: 1n,
  PendingReveal: 2n,
  Settled: 3n,
  Refundable: 4n,
  Refunded: 5n,
} as const;

export const KeyRequestStatus = {
  Rejected: 1n,
  Accepted: 2n,
  Reserved: 3n,
  Paid: 4n,
  PendingKey: 5n,
  Cancelled: 6n,
  Expired: 7n,
} as const;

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
  tipWei: Hex;
  refundableWei: Hex;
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
  Entity: Hex;
  rejectionReason: string | null;
  depositStatus?: Hex;
  Applicant: Address;
  Recipient: Address;
  pendingKeyId?: Hash;
  pendingSinceH?: Hex;
  expiresAtH?: Hex;
  awaitingExpiryCleanup?: boolean;
  keyRevealFee?: KeyRevealFeeResult;
} & ({ phase: "queued"; Status: null } | { phase: "consumed"; Status: Hex });

type KeyUsage = {
  head: CommonHead;
  keyId: Hash;
  inUse: boolean;
  role: "validator" | "sequencer" | null;
  sequencerIndex: Hex | null;
};

type KeyRevealReadSchema =
  | { Method: "metis_getKeyUsage"; Parameters: [Hash, Hex?]; ReturnType: KeyUsage }
  | {
      Method: "metis_getCommonHead";
      Parameters: [];
      ReturnType: (CommonHead & { height: Hex }) | null;
    }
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
    tipWei: BigInt(fee.tipWei),
    refundableWei: BigInt(fee.refundableWei),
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

export const CreateSequencerKind = 8n;
const refundableDeposit = 3n;

/** Keep identity and rejection at the requested height. Refunds can have
 * settled since then, so both claim flags must use one latest request. */
export async function keyDisposition(
  client: PublicClient,
  sequence: bigint,
  height: bigint | undefined,
  item: {
    Kind: Hex;
    Entity: Hex;
    Status: Hex | null;
    depositStatus?: Hex;
    keyRevealFee?: { status: Hex };
    rejectionReason: string | null;
  },
) {
  const latest = height === undefined ? item : await readKeyRequest(client, sequence);
  if (!latest) throw Error("Latest request unavailable");
  const creation = BigInt(item.Kind) === CreateSequencerKind;
  const accepted = item.Status !== null && BigInt(item.Status) === KeyRequestStatus.Accepted;
  return {
    rejectionReason: item.rejectionReason,
    sequencerIndex: creation && accepted ? BigInt(item.Entity) : null,
    canClaimBond:
      creation &&
      latest.depositStatus !== undefined &&
      BigInt(latest.depositStatus) === refundableDeposit,
    canClaimTip:
      latest.keyRevealFee !== undefined &&
      BigInt(latest.keyRevealFee.status) === KeyRevealFeeStatus.Refundable,
  };
}

function readKeyRequest(client: PublicClient, sequence: bigint, height?: bigint) {
  return client.request<KeyRevealRead<"metis_getRequest">>({
    method: "metis_getRequest",
    params: height === undefined ? [toHex(sequence)] : [toHex(sequence), toHex(height)],
  });
}

/** The request and fee use the requested height. Claim flags use the latest installed state. */
export async function getKeyRequestStatus(client: PublicClient, sequence: bigint, height?: bigint) {
  const request = await readKeyRequest(client, sequence, height);
  if (!request) return null;
  return {
    head: request.Head,
    id: request.ID,
    sequence: BigInt(request.Sequence),
    kind: BigInt(request.Kind),
    phase: request.phase,
    entity: BigInt(request.Entity),
    ...(await keyDisposition(client, sequence, height, request)),
    depositStatus: request.depositStatus === undefined ? null : BigInt(request.depositStatus),
    status: request.phase === "queued" ? null : BigInt(request.Status),
    applicant: request.Applicant,
    recipient: request.Recipient,
    pendingKeyId: request.pendingKeyId,
    pendingSinceH: request.pendingSinceH === undefined ? undefined : BigInt(request.pendingSinceH),
    expiresAtH: request.expiresAtH === undefined ? undefined : BigInt(request.expiresAtH),
    awaitingExpiryCleanup: request.awaitingExpiryCleanup ?? false,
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

export async function getKeyUsage(client: PublicClient, keyId: Hash, height?: bigint) {
  if (!isHash(keyId) || keyId === zeroHash) throw Error("nonzero KeyID required");
  const result = await client.request<KeyRevealRead<"metis_getKeyUsage">>({
    method: "metis_getKeyUsage",
    params: height === undefined ? [keyId] : [keyId, toHex(height)],
  });
  if (
    result.keyId.toLowerCase() !== keyId.toLowerCase() ||
    result.inUse !== (result.role !== null) ||
    (result.role === "sequencer") !== (result.sequencerIndex !== null)
  )
    throw Error("inconsistent key binding");
  return {
    ...result,
    sequencerIndex: result.sequencerIndex === null ? null : BigInt(result.sequencerIndex),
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

type KeyRevealPayment = { daFeeWei: bigint; tipWei?: bigint; keyID: Hash };
type KeyRevealTransaction = { to: Address; data: Hex; value: bigint };

function keyRevealValue(daFeeWei: bigint, keyID: Hash, tipWei: bigint, bondWei = 0n) {
  const value = daFeeWei + tipWei + bondWei;
  if (keyID === zeroHash) throw Error("nonzero KeyID required");
  if (daFeeWei < 0n || tipWei < 0n || value > maxUint256)
    throw Error("invalid KeyReveal payment in Wei");
  return value;
}

export function prepareSequencerCreation(
  hub: Address,
  {
    daFeeWei,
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
    to: hub,
    value: keyRevealValue(daFeeWei, keyID, tipWei, bondGwei * 1_000_000_000n),
    data: encodeFunctionData({
      abi: hubABI,
      functionName: "createSequencer",
      args: [refund, beneficiary, keyID, bondGwei, tipWei],
    }),
  };
}

export function prepareSequencerKeyRotation(
  hub: Address,
  {
    daFeeWei,
    tipWei = 0n,
    keyID,
    entity,
    refund,
  }: KeyRevealPayment & { entity: bigint; refund: Address },
): KeyRevealTransaction {
  if (refund === zeroAddress) throw Error("nonzero refund required");
  if (typeof entity !== "bigint" || entity < 0n || entity > maxUint64)
    throw Error("explicit uint64 Sequencer index required");
  return {
    to: hub,
    value: keyRevealValue(daFeeWei, keyID, tipWei),
    data: encodeFunctionData({
      abi: hubABI,
      functionName: "setSequencerKey",
      args: [entity, keyID, refund, tipWei],
    }),
  };
}

export function prepareValidatorAppointment(
  hub: Address,
  {
    daFeeWei,
    tipWei = 0n,
    keyID,
    beneficiary,
    refund,
  }: KeyRevealPayment & {
    beneficiary: Address;
    refund: Address;
  },
): KeyRevealTransaction {
  if (refund === zeroAddress) throw Error("nonzero refund required");
  if (beneficiary === zeroAddress) throw Error("nonzero beneficiary required");
  return {
    to: hub,
    value: keyRevealValue(daFeeWei, keyID, tipWei),
    data: encodeFunctionData({
      abi: hubABI,
      functionName: "appointValidator",
      args: [beneficiary, keyID, refund, tipWei],
    }),
  };
}

/**
 * Check eligibility at one installed CommonHead before preparing a tip increase.
 * The head can advance before execution. Any refund goes to the original fixed recipient.
 */
export async function prepareCheckedKeyRevealTipIncrease(
  client: PublicClient,
  escrow: Address,
  sequence: bigint,
  amountWei: bigint,
): Promise<KeyRevealTransaction> {
  const tx = prepareKeyRevealTipIncrease(escrow, sequence, amountWei);
  const head = await client.request<KeyRevealRead<"metis_getCommonHead">>({
    method: "metis_getCommonHead",
    params: [],
  });
  if (!head || head.height === undefined) throw Error("CommonHead height unavailable");
  const height = BigInt(head.height);
  const fee = await getKeyRevealFee(client, sequence, height);
  if (!fee || fee.head.BlockID !== head.BlockID)
    throw Error("KeyReveal fee unavailable at CommonHead");
  if (fee.status === KeyRevealFeeStatus.PendingAdmission) return tx;
  if (fee.status !== KeyRevealFeeStatus.PendingReveal)
    throw Error("KeyReveal fee cannot accept more tip");

  const request = await readKeyRequest(client, sequence, height);
  if (
    !request ||
    request.Head.BlockID !== head.BlockID ||
    BigInt(request.Sequence) !== sequence ||
    request.Status === null ||
    BigInt(request.Status) !== KeyRequestStatus.PendingKey ||
    request.expiresAtH === undefined ||
    request.pendingSinceH === undefined ||
    BigInt(request.pendingSinceH) > height ||
    !request.pendingKeyId
  )
    throw Error("PendingKey deadline unavailable at CommonHead");
  if (request.awaitingExpiryCleanup || height + 1n >= BigInt(request.expiresAtH))
    throw Error("KeyReveal deadline leaves no eligible next height");
  return tx;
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
