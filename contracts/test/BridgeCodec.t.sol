// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {BridgeCodec as B} from "../contracts/shared/bridge/BridgeCodec.sol";

/// @dev Checks canonical Generic and asset envelopes in both directions against shared vectors.
contract BridgeCodecTest is Test {
    /// @dev Decode Generic wire bytes against a supplied source descriptor.
    function decode(bytes calldata raw, B.SourceDomain calldata source)
        external
        pure
        returns (B.Envelope memory, B.GenericCall memory)
    {
        return B.decodeGeneric(raw, source);
    }

    function testBothSourceDomains() external {
        string memory vectors = vm.readFile("../spec/testvectors/bridge/generic.json");
        for (uint8 direction; direction < 2; direction++) {
            string memory path = string.concat("$[", vm.toString(direction), "].");
            B.SourceDomain memory source = B.SourceDomain(
                1, bytes32(uint256(2)), 3, bytes32(uint256(4)), bytes32(uint256(5)), 1, B.Direction(direction)
            );
            assertEq(abi.encode(source).length, 224);
            bytes memory raw = vm.parseJsonBytes(vectors, string.concat(path, "canonical"));
            (B.Envelope memory envelope, B.GenericCall memory action) = this.decode(raw, source);
            assertEq(action.data, hex"aabbcc");
            assertEq(action.targetGasLimit, 65537);
            assertEq(action.target, address(11));
            assertEq(envelope.sourceDomain, vm.parseJsonBytes32(vectors, string.concat(path, "sourceDomain")));
            assertEq(B.messageID(envelope), vm.parseJsonBytes32(vectors, string.concat(path, "messageID")));
            assertEq(B.leaf(raw), vm.parseJsonBytes32(vectors, string.concat(path, "leaf")));
            assertEq(
                B.sourceKey(envelope.sourceDomain, envelope.sourceSender),
                vm.parseJsonBytes32(vectors, string.concat(path, "sourceKey"))
            );

            vm.expectRevert(B.InvalidEnvelope.selector);
            this.decode(bytes.concat(raw, hex"00"), source);
            bytes memory original = envelope.payload;
            envelope.payload = bytes.concat(original, hex"00");
            if (direction == 0) envelope.sourceFee.canonicalMessageBytes = uint64(abi.encode(envelope).length);
            vm.expectRevert(B.InvalidEnvelope.selector);
            this.decode(abi.encode(envelope), source);
            envelope.payload = original;
            envelope.sourceFee.serviceGasUnits++;
            vm.expectRevert(B.InvalidEnvelope.selector);
            this.decode(abi.encode(envelope), source);
            source.outboxInstanceId = bytes32(uint256(6));
            vm.expectRevert(B.InvalidEnvelope.selector);
            this.decode(raw, source);
        }
    }

    function testUnknownBridgeVersionEvenWithMatchingDomain() external {
        string memory vectors = vm.readFile("../spec/testvectors/bridge/generic.json");
        for (uint8 direction; direction < 2; direction++) {
            bytes memory raw = vm.parseJsonBytes(vectors, string.concat("$[", vm.toString(direction), "].canonical"));
            B.Envelope memory envelope = abi.decode(raw, (B.Envelope));
            B.SourceDomain memory source = B.SourceDomain(
                1,
                bytes32(uint256(2)),
                3,
                bytes32(uint256(4)),
                bytes32(uint256(5)),
                direction == 0 ? 0 : 2,
                B.Direction(direction)
            );
            envelope.sourceDomain = keccak256(abi.encode(keccak256("METIS_SOURCE_DOMAIN_V1"), source));
            vm.expectRevert(B.InvalidEnvelope.selector);
            this.decode(abi.encode(envelope), source);
        }
    }

    /// @dev Decode asset wire bytes and check direction-specific pricing fields.
    function decodeAsset(bytes calldata raw, B.SourceDomain calldata source)
        external
        pure
        returns (B.Envelope memory, B.AssetTransfer memory)
    {
        return B.decodeAsset(raw, source);
    }

    function testBothAssetSourceDomains() external {
        string memory vectors = vm.readFile("../spec/testvectors/bridge/asset.json");
        for (uint8 direction; direction < 2; direction++) {
            string memory path = string.concat("$[", vm.toString(direction), "].");
            B.SourceDomain memory source = B.SourceDomain(
                1, bytes32(uint256(2)), 3, bytes32(uint256(4)), bytes32(uint256(5)), 1, B.Direction(direction)
            );
            bytes memory raw = vm.parseJsonBytes(vectors, string.concat(path, "canonical"));
            (B.Envelope memory e, B.AssetTransfer memory asset) = this.decodeAsset(raw, source);
            assertEq(asset.amount, (1 << 96) + 1);
            assertEq(asset.assetId, bytes32(uint256(5)));
            assertEq(asset.mappingVersion, 3);
            assertEq(asset.recipient, address(11));
            assertEq(asset.refundRecipient, address(12));
            assertEq(B.messageID(e), vm.parseJsonBytes32(vectors, string.concat(path, "messageID")));
            assertEq(B.leaf(raw), vm.parseJsonBytes32(vectors, string.concat(path, "leaf")));
            vm.expectRevert(B.InvalidEnvelope.selector);
            this.decodeAsset(bytes.concat(raw, hex"00"), source);
            assertEq(e.sourceFee.serviceGasUnits, direction == 0 ? 50000 : 0);
            bytes32 original = B.messageID(e);
            e.sourceFee.serviceGasUnits++;
            if (direction == 0) {
                (B.Envelope memory other,) = this.decodeAsset(abi.encode(e), source);
                assertNotEq(B.messageID(other), original);
                assertNotEq(B.leaf(abi.encode(other)), B.leaf(raw));
            } else {
                vm.expectRevert(B.InvalidEnvelope.selector);
                this.decodeAsset(abi.encode(e), source);
            }
            e.sourceFee.serviceGasUnits--;
            e.sourceFee.canonicalMessageBytes++;
            vm.expectRevert(B.InvalidEnvelope.selector);
            this.decodeAsset(abi.encode(e), source);
            e.sourceFee.canonicalMessageBytes--;
            asset.direction = B.Direction(1 - direction);
            e.payload = abi.encode(asset);
            vm.expectRevert(B.InvalidEnvelope.selector);
            this.decodeAsset(abi.encode(e), source);
        }
    }
}
