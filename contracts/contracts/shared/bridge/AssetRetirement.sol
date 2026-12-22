// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {NATIVE_METIS} from "./AssetMappingRegistry.sol";
import {BridgeCodec as B} from "./BridgeCodec.sol";
import {AssetOperation} from "./AssetDisposition.sol";

/// @dev Source closure for a domain and asset mapping. Its next nonce is the exclusive upper bound for
///      retirement refunds once the destination retires the route.
struct RetirementBoundary {
    bytes32 sourceDomain;
    bytes32 outboxInstanceId;
    bytes32 assetId;
    uint32 mappingVersion;
    bytes32 mappingCommitment;
    B.Direction direction;
    uint64 closeSourceNonce;
}

/// @dev Authenticated right to recover the source principal of a permanently failed asset message.
struct RefundEntitlement {
    bytes32 sourceDomain;
    bytes32 messageID;
    bytes32 assetId;
    uint32 mappingVersion;
    uint256 amount;
    address refundRecipient;
    bytes32 sourceAssetCommitment;
    bytes32 retirementBoundaryID;
}

/// @dev Storage proofs for the destination's terminal outcome and refund commitment.
struct EntitlementProof {
    bytes[] terminal;
    bytes[] entitlement;
}

/// @dev Derive the domain-separated identifier of an asset retirement boundary.
function boundaryID(RetirementBoundary memory b) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_ASSET_RETIREMENT_BOUNDARY_V1"), b));
}

/// @dev Derive the source storage slot committing to the specified route's retirement boundary.
function closureSlot(bytes32 domain, bytes32 asset, uint32 version) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_ASSET_CLOSURE_SLOT_V1"), domain, asset, version));
}

/// @dev Derive the destination storage slot committing to the message's refund entitlement.
function entitlementSlot(bytes32 id) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_REFUND_ENTITLEMENT_SLOT_V1"), id));
}

/// @dev Select the source principal operation for the direction and asset type.
function originalOperation(B.Direction direction, uint8 assetType) pure returns (AssetOperation) {
    return
        direction == B.Direction.EthereumToMetis || assetType == NATIVE_METIS
            ? AssetOperation.Lock
            : AssetOperation.Burn;
}

/// @dev Bind the message, mapping, source operation and original refund terms into a principal commitment.
function principalCommitment(B.Envelope memory e, B.AssetTransfer memory a, bytes32 mappingCommitment, uint8 assetType)
    pure
    returns (bytes32)
{
    AssetOperation original = originalOperation(a.direction, assetType);
    return keccak256(
        abi.encode(
            keccak256("METIS_SOURCE_ASSET_V1"),
            B.messageID(e),
            e.sourceDomain,
            e.sourceNonce,
            a.assetId,
            a.mappingVersion,
            mappingCommitment,
            original,
            a.amount,
            a.refundRecipient
        )
    );
}

/// @dev Derive the domain-separated commitment to the full refund entitlement.
function refundCommitment(RefundEntitlement memory entitlement) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_REFUND_ENTITLEMENT_V1"), entitlement));
}
