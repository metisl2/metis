import {
  encodeAbiParameters,
  decodeAbiParameters,
  keccak256,
  parseAbiParameters,
  stringToHex,
  zeroHash,
  type Address,
  type Hash,
  type Hex,
} from "viem";

const descriptorType = parseAbiParameters(
  "(uint256 sourceChainId, bytes32 sourceNetworkInstanceId, uint256 targetChainId, bytes32 targetNetworkInstanceId, bytes32 outboxInstanceId, uint32 bridgeVersion, uint8 direction)",
)[0];
export const actionType = parseAbiParameters("address target,bytes data,uint64 targetGas");

const hashType = { type: "bytes32" } as const;
const bytesType = { type: "bytes" } as const;
const addressType = { type: "address" } as const;
const nonceType = { type: "uint64" } as const;
const kindType = { type: "uint8" } as const;
export const bridgeStatus = {
  none: 0,
  succeeded: 1,
  cancelledByRecipient: 2,
  cancelledByRetirement: 3,
  disabled: 4,
} as const;
export type MessageStatus = (typeof bridgeStatus)[keyof typeof bridgeStatus];

export function isTerminal(status: MessageStatus) {
  return (
    status === bridgeStatus.succeeded ||
    status === bridgeStatus.cancelledByRecipient ||
    status === bridgeStatus.cancelledByRetirement
  );
}

export function messageStatusSlot(messageID: Hash) {
  return keccak256(encodeAbiParameters(parseAbiParameters("bytes32,uint256"), [messageID, 0n]));
}

export const bridgeVersionV1 = 1;
export const assetKind = 1;
export const genericKind = 2;
export const assetType = parseAbiParameters(
  "bytes32 mappingCommitment,uint256 amount,address recipient,address refundRecipient",
);
export const envelopeType = [addressType, kindType, bytesType] as const;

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
  bridgeVersion: number;
  epochCapacity: bigint;
  epoch: bigint;
  epochStartNonce: bigint;
  epochCount: bigint;
  rootGlobalCount: bigint;
  root: Hash;
}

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
    encodeAbiParameters(
      [hashType, hashType, nonceType, nonceType, hashType],
      [
        tag("ROOT_IDENTITY"),
        identity.sourceDomain,
        identity.epochCapacity,
        identity.rootGlobalCount,
        identity.root,
      ],
    ),
  );
}

interface SourceMessage {
  sourceNonce: bigint;
  sourceSender: Address;
}

export interface AssetMessage extends SourceMessage {
  mappingCommitment: Hash;
  amount: bigint;
  recipient: Address;
  refundRecipient: Address;
}

export interface GenericMessage extends SourceMessage {
  target: Address;
  data: Hex;
  targetGas: bigint;
}

const tag = (name: string) => keccak256(stringToHex("METIS_" + name + "_V1"));
const domainTag = tag("SOURCE_DOMAIN");
const idTag = tag("MESSAGE_ID");
const keyTag = tag("SOURCE_KEY");

export function bridgeSourceDomain(source: BridgeSource) {
  if (source.bridgeVersion !== bridgeVersionV1) throw Error("unsupported bridge version");
  if (source.direction !== 0 && source.direction !== 1) throw Error("invalid bridge direction");
  return keccak256(encodeAbiParameters([hashType, descriptorType], [domainTag, source]));
}

export function genericCommitments(source: BridgeSource, m: GenericMessage) {
  return commitments(
    source,
    m,
    genericKind,
    encodeAbiParameters(actionType, [m.target, m.data, m.targetGas]),
  );
}
export function assetCommitments(source: BridgeSource, m: AssetMessage) {
  return commitments(
    source,
    m,
    assetKind,
    encodeAbiParameters(assetType, [m.mappingCommitment, m.amount, m.recipient, m.refundRecipient]),
  );
}
function commitments(source: BridgeSource, m: SourceMessage, kind: number, payload: Hex) {
  const sourceDomain = bridgeSourceDomain(source);
  const canonical = encodeAbiParameters(envelopeType, [m.sourceSender, kind, payload]);
  const messageID = bridgeMessageID(sourceDomain, m.sourceNonce, canonical);
  const sourceKey = keccak256(
    encodeAbiParameters([hashType, hashType, addressType], [keyTag, sourceDomain, m.sourceSender]),
  );
  return { sourceDomain, canonical, messageID, leaf: messageID, sourceKey };
}

export function bridgeEnvelope(raw: Hex) {
  const decoded = decodeAbiParameters(envelopeType, raw);
  const [sender, kind, payload] = decoded;
  if (encodeAbiParameters(envelopeType, decoded) !== raw.toLowerCase() || !BigInt(sender))
    throw Error("invalid bridge envelope");
  if (kind === assetKind) {
    const asset = decodeAbiParameters(assetType, payload);
    if (encodeAbiParameters(assetType, asset) !== payload || asset.some((x) => !BigInt(x)))
      throw Error("invalid asset payload");
  } else if (kind === genericKind) {
    const call = decodeAbiParameters(actionType, payload);
    if (encodeAbiParameters(actionType, call) !== payload || !BigInt(call[0]) || !call[2])
      throw Error("invalid generic payload");
  } else throw Error("unsupported message type");
  return decoded;
}
export function bridgeMessageID(domain: Hash, nonce: bigint, raw: Hex) {
  return messageIdentity(domain, nonce, ...bridgeEnvelope(raw));
}
export function messageIdentity(
  domain: Hash,
  nonce: bigint,
  sender: Address,
  kind: number,
  payload: Hex,
) {
  return keccak256(
    encodeAbiParameters(
      [hashType, hashType, nonceType, addressType, kindType, bytesType],
      [idTag, domain, nonce, sender, kind, payload],
    ),
  );
}
export function bridgeTreeSlot(domain: Hash) {
  return keccak256(encodeAbiParameters([hashType, hashType], [domain, zeroHash]));
}
