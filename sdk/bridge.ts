import {
  encodeAbiParameters,
  decodeAbiParameters,
  keccak256,
  parseAbiParameters,
  stringToHex,
  type Address,
  type Hash,
  type Hex,
} from "viem";

const descriptorType = parseAbiParameters(
  "(uint256 sourceChainId, bytes32 sourceNetworkInstanceId, uint256 targetChainId, bytes32 targetNetworkInstanceId, bytes32 outboxInstanceId, uint32 bridgeVersion, uint8 direction)",
)[0];
const feeType = parseAbiParameters(
  "(uint64 feeVersion, uint256 amountWei, uint64 canonicalMessageBytes, uint64 serviceGasUnits)",
)[0];
export const actionType = parseAbiParameters("(address target, bytes data, uint64 targetGasLimit)");
const hashType = { type: "bytes32" } as const;
const bytesType = { type: "bytes" } as const;
const addressType = { type: "address" } as const;
const nonceType = { type: "uint64" } as const;
const kindType = { type: "uint8" } as const;
export const bridgeStatus = {
  none: 0,
  succeeded: 1,
  failed: 2,
  disabled: 3,
} as const;
export type MessageStatus = (typeof bridgeStatus)[keyof typeof bridgeStatus];

export function isTerminal(status: MessageStatus) {
  return status === bridgeStatus.succeeded || status === bridgeStatus.failed;
}

export function messageStatusSlot(messageID: Hash) {
  return keccak256(encodeAbiParameters(parseAbiParameters("bytes32,uint256"), [messageID, 0n]));
}

export const bridgeVersionV1 = 1;
export const assetKind = 1;
export const genericKind = 2;
export const assetType = parseAbiParameters(
  "(bytes32 assetId, uint32 mappingVersion, uint8 direction, uint256 amount, address recipient, address refundRecipient)",
);
const envelopeType = [
  { type: "tuple", components: [hashType, nonceType, addressType, kindType, feeType, bytesType] },
] as const;

export interface BridgeSource {
  sourceChainId: bigint;
  sourceNetworkInstanceId: Hash;
  targetChainId: bigint;
  targetNetworkInstanceId: Hash;
  outboxInstanceId: Hash;
  bridgeVersion: number;
  direction: 0 | 1;
}

export interface RootIdentity {
  sourceDomain: Hash;
  outboxInstanceId: Hash;
  bridgeVersion: number;
  epochCapacity: bigint;
  epoch: bigint;
  epochStartNonce: bigint;
  epochCount: bigint;
  rootGlobalCount: bigint;
  root: Hash;
}

export const rootIdentityType = parseAbiParameters(
  "(bytes32 sourceDomain, bytes32 outboxInstanceId, uint32 bridgeVersion, uint64 epochCapacity, uint64 epoch, uint64 epochStartNonce, uint64 epochCount, uint64 rootGlobalCount, bytes32 root)",
)[0];

export function validateRootIdentity(r: RootIdentity) {
  if (r.bridgeVersion !== bridgeVersionV1) throw Error("unsupported bridge version");
  if (
    r.epochCapacity < 1n ||
    r.epochCapacity > 1n << 32n ||
    r.epochStartNonce !== r.epoch * r.epochCapacity ||
    r.epochCount < 1n ||
    r.epochCount > r.epochCapacity ||
    r.rootGlobalCount !== r.epochStartNonce + r.epochCount
  )
    throw Error("invalid root epoch");
}

export function bridgeRootIdentityID(identity: RootIdentity) {
  validateRootIdentity(identity);
  return keccak256(
    encodeAbiParameters([hashType, rootIdentityType], [tag("ROOT_IDENTITY"), identity]),
  );
}

interface SourceMessage {
  sourceNonce: bigint;
  sourceSender: Address;
  feeVersion: bigint;
  amountWei: bigint;
}

export interface AssetMessage extends SourceMessage {
  assetId: Hash;
  mappingVersion: number;
  amount: bigint;
  recipient: Address;
  refundRecipient: Address;
}

export interface GenericMessage extends SourceMessage {
  target: Address;
  data: Hex;
  targetGasLimit: bigint;
}

const tag = (name: string) => keccak256(stringToHex("METIS_" + name + "_V1"));
const domainTag = tag("SOURCE_DOMAIN");
const payloadTag = tag("MESSAGE_PAYLOAD");
const idTag = tag("MESSAGE_ID");
const leafTag = tag("IMT_LEAF");
const keyTag = tag("SOURCE_KEY");

export function bridgeSourceDomain(source: BridgeSource) {
  if (source.bridgeVersion !== bridgeVersionV1) throw Error("unsupported bridge version");
  if (source.direction !== 0 && source.direction !== 1) throw Error("invalid bridge direction");
  return keccak256(encodeAbiParameters([hashType, descriptorType], [domainTag, source]));
}

export function genericCommitments(source: BridgeSource, message: GenericMessage) {
  return commitments(
    source,
    message,
    genericKind,
    encodeAbiParameters(actionType, [message]),
    message.targetGasLimit,
  );
}

export function assetCommitments(
  source: BridgeSource,
  message: AssetMessage,
  serviceGasUnits: bigint,
) {
  if (source.direction === 1 && serviceGasUnits !== 0n) throw Error("invalid fixed fee units");
  const payload = encodeAbiParameters(assetType, [{ ...message, direction: source.direction }]);
  return commitments(source, message, assetKind, payload, serviceGasUnits);
}

function commitments(
  source: BridgeSource,
  message: SourceMessage,
  kind: number,
  payload: Hex,
  gasUnits: bigint,
) {
  const sourceDomain = bridgeSourceDomain(source);
  const fee = {
    feeVersion: message.feeVersion,
    amountWei: message.amountWei,
    canonicalMessageBytes: 0n,
    serviceGasUnits: source.direction === 0 ? gasUnits : 0n,
  };
  const encode = () =>
    encodeAbiParameters(envelopeType, [
      [sourceDomain, message.sourceNonce, message.sourceSender, kind, fee, payload],
    ]);
  if (source.direction === 0) fee.canonicalMessageBytes = BigInt((encode().length - 2) / 2);
  const canonical = encode();
  const messageID = messageIdentity(
    sourceDomain,
    message.sourceNonce,
    message.sourceSender,
    kind,
    fee,
    payload,
  );
  const leaf = bridgeLeaf(canonical);
  const sourceKey = keccak256(
    encodeAbiParameters(
      [hashType, hashType, addressType],
      [keyTag, sourceDomain, message.sourceSender],
    ),
  );
  return { sourceDomain, canonical, messageID, leaf, sourceKey };
}

export function bridgeEnvelope(raw: Hex) {
  const [envelope] = decodeAbiParameters(envelopeType, raw);
  if (encodeAbiParameters(envelopeType, [envelope]) !== raw)
    throw Error("noncanonical bridge Envelope");
  return envelope;
}

export function bridgeMessageID(raw: Hex) {
  return messageIdentity(...bridgeEnvelope(raw));
}

/** Derive the message ID from the fields of a decoded canonical envelope. */
export function messageIdentity(
  sourceDomain: Hash,
  nonce: bigint,
  sender: Address,
  kind: number,
  fee: {
    feeVersion: bigint;
    amountWei: bigint;
    canonicalMessageBytes: bigint;
    serviceGasUnits: bigint;
  },
  payload: Hex,
) {
  const payloadHash = keccak256(
    encodeAbiParameters(
      [hashType, addressType, feeType, bytesType],
      [payloadTag, sender, fee, payload],
    ),
  );
  return keccak256(
    encodeAbiParameters(
      [hashType, hashType, nonceType, kindType, hashType],
      [idTag, sourceDomain, nonce, kind, payloadHash],
    ),
  );
}

/** Source storage namespace for a single Genesis-approved Outbox instance. */
export function bridgeTreeSlot(sourceDomain: Hash): Hash {
  return keccak256(
    encodeAbiParameters(
      [hashType, hashType],
      [keccak256(stringToHex("METIS_OUTBOX_TREE_V1")), sourceDomain],
    ),
  );
}

export function bridgeLeaf(canonical: Hex): Hash {
  return keccak256(encodeAbiParameters([hashType, bytesType], [leafTag, canonical]));
}
