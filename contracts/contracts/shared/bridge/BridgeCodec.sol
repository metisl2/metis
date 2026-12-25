// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {SourceDomain, Envelope, MessageType, GenericCall, AssetTransfer} from "./Bridge.sol";

/// @notice Expanded ABI preimages shared by both directions.
library BridgeCodec {
    error InvalidEnvelope();

    // Malformed domains invalidate the entire batch.
    function domain(SourceDomain memory d) internal pure returns (bytes32) {
        // forge-lint: disable-next-line(require-revert-in-loop)
        require(d.bridgeVersion == 1, InvalidEnvelope());
        return keccak256(abi.encode(keccak256("METIS_SOURCE_DOMAIN_V1"), d));
    }

    function sourceKey(bytes32 source, address sender) internal pure returns (bytes32) {
        return keccak256(abi.encode(keccak256("METIS_SOURCE_KEY_V1"), source, sender));
    }

    // Each leaf must identify a valid message.
    function messageID(bytes32 source, uint64 nonce, Envelope memory e) internal pure returns (bytes32) {
        // forge-lint: disable-next-line(require-revert-in-loop)
        require(e.sourceSender != address(0), InvalidEnvelope());
        return keccak256(
            abi.encode(keccak256("METIS_MESSAGE_ID_V1"), source, nonce, e.sourceSender, e.messageType, e.payload)
        );
    }

    function decodeEnvelope(bytes calldata raw) internal pure returns (Envelope memory e) {
        (e.sourceSender, e.messageType, e.payload) = abi.decode(raw, (address, MessageType, bytes));
        require(
            e.sourceSender != address(0)
                && keccak256(raw) == keccak256(abi.encode(e.sourceSender, e.messageType, e.payload)),
            InvalidEnvelope()
        );
        if (e.messageType == MessageType.GenericCall) {
            genericAction(e.payload);
        } else {
            require(e.messageType == MessageType.AssetTransfer, InvalidEnvelope());
            assetAction(e.payload);
        }
    }

    // Require canonical encoding for every generic payload.
    function genericAction(bytes memory payload) internal pure returns (GenericCall memory g) {
        (g.target, g.data, g.targetGas) = abi.decode(payload, (address, bytes, uint64));
        // forge-lint: disable-next-item(require-revert-in-loop)
        require(
            g.target != address(0) && g.targetGas != 0
                && keccak256(payload) == keccak256(abi.encode(g.target, g.data, g.targetGas)),
            InvalidEnvelope()
        );
    }

    // Require canonical encoding for every asset payload.
    function assetAction(bytes memory payload) internal pure returns (AssetTransfer memory a) {
        a = abi.decode(payload, (AssetTransfer));
        // forge-lint: disable-next-item(require-revert-in-loop)
        require(
            payload.length == 128 && a.mappingCommitment != 0 && a.amount != 0 && a.recipient != address(0)
                && a.refundRecipient != address(0),
            InvalidEnvelope()
        );
    }

    function callHash(bytes32 id, bytes32 key, address target, bytes memory data, uint64 effective)
        internal
        pure
        returns (bytes32)
    {
        return keccak256(abi.encode(keccak256("METIS_GENERIC_CALL_V1"), id, key, target, data, effective));
    }
}
