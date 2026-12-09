// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {BatchManifest, batchId} from "../contracts/l1/BatchManifest.sol";

import {
    blobRoot,
    authenticateBlobRange,
    InvalidBlobRangeProof,
    BLOB_LEAF,
    BLOB_NODE,
    BLOB_ROOT
} from "../contracts/l1/BlobCoverage.sol";

/// @dev Checks batch identifiers and Blob ranges against shared vectors.
contract BatchManifestTest is Test {
    function testSignedHistoryVector() public view {
        string memory json = vm.readFile("../spec/testvectors/da/maximum-record-openings.json");
        BatchManifest memory m = BatchManifest({
            networkInstanceId: vm.parseJsonBytes32(json, ".Manifest.networkInstanceId"),
            daCodecVersion: uint32(vm.parseJsonUint(json, ".Manifest.daCodecVersion")),
            authListCommitment: vm.parseJsonBytes32(json, ".Manifest.authListCommitment"),
            startHeight: uint64(vm.parseJsonUint(json, ".Manifest.startHeight")),
            endHeight: uint64(vm.parseJsonUint(json, ".Manifest.endHeight")),
            parentBlockId: vm.parseJsonBytes32(json, ".Manifest.parentBlockId"),
            lastBlockId: vm.parseJsonBytes32(json, ".Manifest.lastBlockId"),
            replayCommitment: vm.parseJsonBytes32(json, ".Manifest.replayCommitment"),
            encodedLength: uint64(vm.parseJsonUint(json, ".Manifest.encodedLength")),
            blobHashesRoot: vm.parseJsonBytes32(json, ".Manifest.blobHashesRoot")
        });
        bytes32 expected = vm.parseJsonBytes32(json, ".Batch");
        assertEq(batchId(m), expected);
        bytes32[] memory hashes = vm.parseJsonBytes32Array(json, ".BlobVersionedHashes");
        assertEq(blobRoot(hashes), m.blobHashesRoot);
        (hashes[0], hashes[1]) = (hashes[1], hashes[0]);
        m.blobHashesRoot = blobRoot(hashes);
        assertNotEq(batchId(m), expected);
    }

    function checkRange(bytes32 root, uint256 total, uint256 offset, uint256 count, bytes32[] calldata proof)
        external
        view
    {
        authenticateBlobRange(root, total, offset, count, proof);
    }

    function testMerkleRangeVector() public {
        string memory v = vm.readFile("../spec/testvectors/da/merkle-range.json");
        bytes32[] memory hashes = vm.parseJsonBytes32Array(v, ".hashes");
        bytes32 root = vm.parseJsonBytes32(v, ".root");
        bytes32[] memory proof = vm.parseJsonBytes32Array(v, ".proof");
        uint256 offset = vm.parseJsonUint(v, ".offset");
        uint256 count = vm.parseJsonUint(v, ".count");
        assertEq(blobRoot(hashes), root);
        bytes32[] memory part = new bytes32[](count);
        for (uint256 i; i < count; ++i) part[i] = hashes[offset + i];
        vm.blobhashes(part);
        this.checkRange(root, hashes.length, offset, count, proof);
        (proof[0], proof[1]) = (proof[1], proof[0]);
        vm.expectRevert(InvalidBlobRangeProof.selector);
        this.checkRange(root, hashes.length, offset, count, proof);
    }

    function testMerkleRangeBoundaryVectors() public {
        string memory v = vm.readFile("../spec/testvectors/da/merkle-range.json");
        bytes32[] memory samples = vm.parseJsonBytes32Array(v, ".hashes");
        for (uint256 row; row < 6; ++row) {
            string memory key = string.concat(".boundaries[", vm.toString(row), "]");
            uint256 total = vm.parseJsonUint(v, string.concat(key, ".total"));
            uint256 offset = vm.parseJsonUint(v, string.concat(key, ".offset"));
            uint256 count = vm.parseJsonUint(v, string.concat(key, ".count"));
            bytes32 root = vm.parseJsonBytes32(v, string.concat(key, ".root"));
            bytes32[] memory proof = vm.parseJsonBytes32Array(v, string.concat(key, ".proof"));
            bytes32[] memory hashes = new bytes32[](total);
            for (uint256 i; i < total; ++i) hashes[i] = samples[i % 63];
            assertEq(blobRoot(hashes), root);
            bytes32[] memory part = new bytes32[](count);
            for (uint256 i; i < count; ++i) part[i] = hashes[offset + i];
            vm.blobhashes(part);
            this.checkRange(root, total, offset, count, proof);
        }
    }

    function testMixedSubtreeCannotHideNoncanonicalPadding() public {
        bytes32[] memory hashes = new bytes32[](2);
        hashes[0] = bytes32(uint256(1) << 248);
        hashes[1] = hashes[0];
        vm.blobhashes(hashes);
        bytes32 lower = keccak256(
            abi.encode(
                BLOB_NODE,
                keccak256(abi.encode(BLOB_LEAF, uint32(0), hashes[0])),
                keccak256(abi.encode(BLOB_LEAF, uint32(1), hashes[1]))
            )
        );
        bytes32 realThird = keccak256(abi.encode(BLOB_LEAF, uint32(2), hashes[0]));
        bytes32 mixed = keccak256(abi.encode(BLOB_NODE, realThird, bytes32(0)));
        bytes32 invalidRoot =
            keccak256(abi.encode(BLOB_ROOT, uint32(3), keccak256(abi.encode(BLOB_NODE, lower, mixed))));
        bytes32[] memory proof = new bytes32[](1);
        proof[0] = mixed;
        vm.expectRevert(InvalidBlobRangeProof.selector);
        this.checkRange(invalidRoot, 3, 0, 2, proof);
    }
}
