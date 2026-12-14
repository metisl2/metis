import {
  encodeFunctionData,
  isAddressEqual,
  maxUint64,
  parseAbi,
  toHex,
  zeroAddress,
  type Address,
  type Hex,
  type PublicClient,
} from "viem";
import { encodeSetParameters } from "./execution.ts";
import { KeyRevealFeeStatus, KeyRequestStatus } from "./key-reveal.ts";

const ownerABI = parseAbi(["function owner() view returns (address)"]);
const hubABI = parseAbi([
  "function sequencers(uint64) view returns (address,bool,uint64)",
  "function pendingOwners(uint64) view returns (address,uint64)",
  "function exported() view returns (uint64)",
  "function topUp(uint64) payable returns (uint64)",
  "function topUpBid(uint64) payable returns (uint64)",
  "function request(uint8,uint64,address,uint64) returns (uint64)",
  "function nominateOwner(uint64,address) returns (uint64)",
  "function configurePayout(uint64,address) returns (uint64)",
  "function acceptOwner(uint64,uint64) returns (uint64)",
  "function forceRemoveSequencer(uint64) returns (uint64)",
  "function authorizeSequencer(uint64,bool) returns (uint64)",
  "function restoreSequencer(uint64) returns (uint64)",
]);
const treasuryABI = parseAbi(["function fundRewardPool(uint64)"]);
const gwei = 1_000_000_000n;

function indexOfMember(index: bigint) {
  if (typeof index !== "bigint" || index < 0n || index > maxUint64)
    throw new RangeError("Explicit uint64 sequencerIndex required");
  return index;
}

function wei(amountGwei: bigint) {
  if (typeof amountGwei !== "bigint" || amountGwei <= 0n || amountGwei > maxUint64)
    throw new RangeError("Positive whole uint64 Gwei required");
  return amountGwei * gwei;
}

export async function getMemberAdmission(
  client: PublicClient,
  hub: Address,
  sequencerIndex: bigint,
  blockNumber?: bigint,
) {
  const index = indexOfMember(sequencerIndex);
  const block = blockNumber ?? (await client.getBlockNumber({ cacheTime: 0 }));
  const read = { address: hub, abi: hubABI, blockNumber: block };
  const [[owner, exiting, lastRequest], [nominee, nomination], exported] = await Promise.all([
    client.readContract({ ...read, functionName: "sequencers", args: [index] }),
    client.readContract({ ...read, functionName: "pendingOwners", args: [index] }),
    client.readContract({ ...read, functionName: "exported" }),
  ]);
  return {
    block,
    owner,
    exiting,
    lastRequest,
    nominee,
    nomination,
    exported,
    sequencerIndex: index,
    pendingSequence: lastRequest > exported ? lastRequest : null,
  };
}

type MemberAction =
  | { action: "topUp" | "topUpBid"; amountGwei: bigint }
  | { action: "withdrawPrincipal" | "withdrawBidBalance"; amountGwei: bigint; recipient: Address }
  | { action: "exit" }
  | { action: "nominateOwner"; nominee: Address }
  | { action: "configurePayout"; beneficiary: Address }
  | { action: "acceptOwner"; nomination: bigint };

/** Preflight the shared Hub slot immediately before signing. CL can still reject a
 * queued top-up and credit the payer directly at the consuming EndBlock. */
export async function prepareMemberRequest(
  client: PublicClient,
  hub: Address,
  input: MemberAction & { caller: Address; sequencerIndex: bigint },
) {
  const { action, sequencerIndex: index, caller } = input;
  if ("refund" in input) throw Error("Member requests have no refund input");
  const state = await getMemberAdmission(client, hub, index);
  if (state.owner === zeroAddress) throw Error("Unknown or retired Sequencer");
  if (state.pendingSequence !== null)
    throw Error("Awaiting export of request " + state.pendingSequence);
  const withdrawal = action === "withdrawPrincipal" || action === "withdrawBidBalance";
  if (state.exiting && !withdrawal) throw Error("Exiting members may only withdraw principal");
  const tx = { to: hub, value: 0n };
  if (action === "acceptOwner") {
    if (
      !state.nomination ||
      input.nomination !== state.nomination ||
      !isAddressEqual(state.nominee, caller)
    )
      throw Error("Nominee or nomination mismatch");
    return {
      ...tx,
      data: encodeFunctionData({
        abi: hubABI,
        functionName: action,
        args: [index, input.nomination],
      }),
    };
  }
  if (!isAddressEqual(caller, state.owner)) throw Error("Sequencer Owner required");
  if (action === "nominateOwner" || action === "configurePayout") {
    const target = action === "nominateOwner" ? input.nominee : input.beneficiary;
    if (action === "configurePayout" && isAddressEqual(target, zeroAddress))
      throw Error("A nonzero beneficiary is required");
    return {
      ...tx,
      data: encodeFunctionData({ abi: hubABI, functionName: action, args: [index, target] }),
    };
  }
  if (action === "topUp" || action === "topUpBid") {
    if ("recipient" in input) throw Error("Member deposits bind the original payer");
    return {
      ...tx,
      value: wei(input.amountGwei),
      data: encodeFunctionData({ abi: hubABI, functionName: action, args: [index] }),
    };
  }
  if (withdrawal) {
    wei(input.amountGwei);
    if (isAddressEqual(input.recipient, zeroAddress)) throw Error("Withdrawal recipient required");
  } else if (action !== "exit" || "amountGwei" in input || "recipient" in input) {
    throw Error("Invalid member request");
  }
  return {
    ...tx,
    data: encodeFunctionData({
      abi: hubABI,
      functionName: "request",
      args: withdrawal
        ? [action === "withdrawPrincipal" ? 2 : 17, index, input.recipient, input.amountGwei]
        : [5, index, zeroAddress, 0n],
    }),
  };
}

/** Treasury contributions are nonrefundable. No value is sent by the signer. */
export async function prepareRewardFunding(
  client: PublicClient,
  treasury: Address,
  caller: Address,
  amountGwei: bigint,
) {
  const debit = wei(amountGwei);
  const blockNumber = await client.getBlockNumber({ cacheTime: 0 });
  const [owner, balance] = await Promise.all([
    client.readContract({ address: treasury, abi: ownerABI, functionName: "owner", blockNumber }),
    client.getBalance({ address: treasury, blockNumber }),
  ]);
  if (!isAddressEqual(owner, caller) || balance < debit)
    throw Error("Treasury Owner and sufficient Treasury balance required");
  return {
    balanceWei: balance,
    remainingWei: balance - debit,
    transaction: {
      to: treasury,
      value: 0n,
      data: encodeFunctionData({
        abi: treasuryABI,
        functionName: "fundRewardPool",
        args: [amountGwei],
      }),
    },
  };
}

type Policy = {
  minBondGwei: bigint;
  maxBidGwei: bigint;
  slashGwei: bigint;
  maxBondGwei: bigint;
  maxBondBoostBPS: bigint;
};

/** Display current governance values and the roster used for creation previews.
 * Admission and reveal each recheck capacity and the minimum. No slot is reserved. */
export async function getSequencerPolicy(client: PublicClient, height?: bigint) {
  const config = await client.request<{
    Method: "metis_getNativeConfig";
    Parameters: [Hex?];
    ReturnType: {
      Head: { H: number; E: number };
      minBondGwei: Hex;
      maxBidGwei: Hex;
      slashGwei: Hex;
      maxBondGwei: Hex;
      maxBondBoostBPS: Hex;
      FixedRewardGwei: Hex;
      jailSeconds: Hex;
      MaturityDelaySeconds: Hex;
      maxSequencers: Hex;
      lastSequencerIndex: Hex;
      registeredSequencerIndices: Hex[];
      activeSequencerIndices: Hex[] | null;
    };
  }>({ method: "metis_getNativeConfig", params: height === undefined ? [] : [toHex(height)] });
  const { H, E } = config.Head;
  if (!Number.isSafeInteger(H) || !Number.isSafeInteger(E)) throw Error("Unsafe installed height");
  const registered = config.registeredSequencerIndices.map(BigInt);
  const maxSequencers = BigInt(config.maxSequencers);
  const lastSequencerIndex = BigInt(config.lastSequencerIndex);
  return {
    height: BigInt(H),
    executionBlock: BigInt(E),
    minBondGwei: BigInt(config.minBondGwei),
    maxBidGwei: BigInt(config.maxBidGwei),
    slashGwei: BigInt(config.slashGwei),
    maxBondGwei: BigInt(config.maxBondGwei),
    maxBondBoostBPS: BigInt(config.maxBondBoostBPS),
    fixedRewardGwei: BigInt(config.FixedRewardGwei),
    jailSeconds: BigInt(config.jailSeconds),
    maturityDelaySeconds: BigInt(config.MaturityDelaySeconds),
    maxSequencers,
    lastSequencerIndex,
    indexSpaceExhausted: lastSequencerIndex === maxUint64,
    registered,
    remainingSlots: maxSequencers - BigInt(registered.length),
    activeAtOpen: config.activeSequencerIndices?.map(BigInt) ?? null,
  };
}

/** The exact common denominator supports display rounding after comparison.
 * Equal maximum bids favor larger capped Bonds. Only the bid is paid. */
export function previewOffer(policy: Policy, bondGwei: bigint, bidGwei: bigint) {
  const {
    minBondGwei: min,
    maxBidGwei: max,
    slashGwei: slash,
    maxBondGwei: cap,
    maxBondBoostBPS: boost,
  } = policy;
  encodeSetParameters(2n, [min, max, slash, cap, boost]);
  if (bondGwei < min || bondGwei > maxUint64 || bidGwei < 0n || bidGwei > max)
    throw new RangeError("Bond or bid outside policy");
  const effectiveBondGwei = bondGwei > cap ? cap : bondGwei;
  const denominator = 10_000n * (cap - min);
  const score = bidGwei * (denominator + boost * (effectiveBondGwei - min));
  return { effectiveBondGwei, bidGwei, score, denominator };
}

function readMember(client: PublicClient, index: bigint, height: bigint) {
  return client.request<{
    Method: "metis_getSequencer";
    Parameters: [Hex, Hex];
    ReturnType: {
      owner: Address;
      activeGwei: Hex;
      registered: boolean;
      permission: boolean;
      slashRestricted: boolean;
    } | null;
  }>({ method: "metis_getSequencer", params: [toHex(index), toHex(height)] });
}

/** Validate complete governance replacements. A higher minimum needs a recoverable
 * member even when that member is temporarily jailed. CL repeats this check
 * against the final roster of the block consuming the proposal. */
export async function preparePolicyUpdate(
  client: PublicClient,
  hub: Address,
  caller: Address,
  update:
    | ({ family: 2n } & Policy)
    | { family: 3n; fixedRewardGwei: bigint; jailSeconds: bigint; maturityDelaySeconds: bigint },
) {
  if (update.family !== 2n && update.family !== 3n) throw new RangeError("Invalid policy family");
  const data =
    update.family === 2n
      ? encodeSetParameters(2n, [
          update.minBondGwei,
          update.maxBidGwei,
          update.slashGwei,
          update.maxBondGwei,
          update.maxBondBoostBPS,
        ])
      : encodeSetParameters(3n, [
          update.fixedRewardGwei,
          update.jailSeconds,
          update.maturityDelaySeconds,
          0n,
          0n,
        ]);
  const policy = await getSequencerPolicy(client);
  const admin = await client.readContract({
    address: hub,
    abi: ownerABI,
    functionName: "owner",
    blockNumber: policy.executionBlock,
  });
  if (!isAddressEqual(caller, admin)) throw Error("Hub Owner required");
  if (update.family === 2n && update.minBondGwei > policy.minBondGwei) {
    const members = await Promise.all(
      policy.registered.map((index) => readMember(client, index, policy.height)),
    );
    if (
      !members.some(
        (member) =>
          member?.registered &&
          member.permission &&
          !member.slashRestricted &&
          BigInt(member.activeGwei) >= update.minBondGwei,
      )
    )
      throw Error("Proposed minimum leaves no recoverable Sequencer");
  }
  return { to: hub, data, value: 0n };
}

/** Removal permanently retires this index and frees one roster slot.
 * Principal remains withdrawable by the member. Earlier requests may alter the shortfall before consumption. */
export async function prepareSequencerAdministration(
  client: PublicClient,
  hub: Address,
  caller: Address,
  sequencerIndex: bigint,
  action: "approve" | "revoke" | "restore" | "remove",
) {
  const index = indexOfMember(sequencerIndex);
  const policy = await getSequencerPolicy(client);
  const [admin, member] = await Promise.all([
    client.readContract({
      address: hub,
      abi: ownerABI,
      functionName: "owner",
      blockNumber: policy.executionBlock,
    }),
    readMember(client, index, policy.height),
  ]);
  if (!isAddressEqual(caller, admin) || !member?.registered)
    throw Error("Hub Owner and registered target required");
  const bondGwei = BigInt(member.activeGwei);
  const minimum = policy.minBondGwei;
  const shortfallGwei = minimum > bondGwei ? minimum - bondGwei : 0n;
  if (action === "remove" && !shortfallGwei) throw Error("Only underbonded members may be removed");
  if (!["approve", "revoke", "restore", "remove"].includes(action))
    throw Error("Invalid administrative action");
  const data =
    action === "remove" || action === "restore"
      ? encodeFunctionData({
          abi: hubABI,
          functionName: action === "remove" ? "forceRemoveSequencer" : "restoreSequencer",
          args: [index],
        })
      : encodeFunctionData({
          abi: hubABI,
          functionName: "authorizeSequencer",
          args: [index, action === "approve"],
        });
  return {
    index,
    owner: member.owner,
    bondGwei,
    shortfallGwei,
    transaction: { to: hub, value: 0n, data },
  };
}

type DepositRequest = {
  Kind: Hex;
  Sequence: Hex;
  Entity: Hex;
  AmountGwei: Hex;
  Applicant: Address;
  Recipient: Address;
  depositStatus?: Hex;
  keyRevealFee?: { status: Hex };
} & ({ phase: "queued"; Status: null } | { phase: "consumed"; Status: Hex });

/** Keep the CL decision separate from payment. Only creation exposes a
 * principal claim, and its sponsored Tip has its own claim status. */
export async function getDepositStatus(client: PublicClient, sequence: bigint, height?: bigint) {
  const item = await client.request<{
    Method: "metis_getRequest";
    Parameters: [Hex, Hex?];
    ReturnType: DepositRequest | null;
  }>({
    method: "metis_getRequest",
    params: height === undefined ? [toHex(sequence)] : [toHex(sequence), toHex(height)],
  });
  if (!item) return null;
  if (item.phase !== "queued" && item.phase !== "consumed") throw Error("Invalid request phase");
  if (item.depositStatus === undefined) throw Error("Expected a deposit request");
  const status = item.phase === "queued" ? null : BigInt(item.Status);
  const depositStatus = BigInt(item.depositStatus);
  const common = {
    phase: item.phase,
    status,
    depositStatus,
    sequence: BigInt(item.Sequence),
    payer: item.Applicant,
    amountGwei: BigInt(item.AmountGwei),
  };
  const kind = BigInt(item.Kind);
  if (kind === 1n) return { ...common, action: "fundRewardPool" as const };
  if (kind === 0n || kind === 16n) {
    return {
      ...common,
      action: kind === 0n ? ("topUp" as const) : ("topUpBid" as const),
      sequencerIndex: BigInt(item.Entity),
      directlyRefunded: status === KeyRequestStatus.Rejected && depositStatus === 4n,
    };
  }
  if (kind === 8n) {
    return {
      ...common,
      action: "createSequencer" as const,
      refund: item.Recipient,
      canClaimBond: depositStatus === 3n,
      canClaimTip:
        item.keyRevealFee !== undefined &&
        BigInt(item.keyRevealFee.status) === KeyRevealFeeStatus.Refundable,
    };
  }
  throw Error("Expected a deposit request");
}
