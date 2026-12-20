// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {Test} from "forge-std/Test.sol";
import {L1Settlement} from "../contracts/l1/L1Settlement.sol";
import {
    BatchManifest,
    batchId,
    metadataCommitment,
    packCodecAndLength,
    packRange,
    unpackCodecAndLength,
    unpackRange
} from "../contracts/l1/BatchManifest.sol";

import {
    blobRoot,
    reconstructBlobRoot,
    InvalidBlobRangeProof,
    BLOB_LEAF,
    BLOB_NODE,
    BLOB_ROOT
} from "../contracts/l1/BlobCoverage.sol";

/// @dev Checks batch identifiers and Blob ranges against shared vectors.
contract BatchManifestTest is Test {
    function readManifest(string memory json, string memory key) private pure returns (BatchManifest memory) {
        return BatchManifest({
            networkInstanceId: vm.parseJsonBytes32(json, string.concat(key, ".networkInstanceId")),
            codecAndLength: packCodecAndLength(
                uint32(vm.parseJsonUint(json, string.concat(key, ".daCodecVersion"))),
                uint64(vm.parseJsonUint(json, string.concat(key, ".encodedLength")))
            ),
            authListCommitment: vm.parseJsonBytes32(json, string.concat(key, ".authListCommitment")),
            range: packRange(
                uint64(vm.parseJsonUint(json, string.concat(key, ".startHeight"))),
                uint64(vm.parseJsonUint(json, string.concat(key, ".endHeight"))),
                uint64(vm.parseJsonUint(json, string.concat(key, ".startExecutionTime"))),
                uint64(vm.parseJsonUint(json, string.concat(key, ".endExecutionTime")))
            ),
            parentBlockId: vm.parseJsonBytes32(json, string.concat(key, ".parentBlockId")),
            lastBlockId: vm.parseJsonBytes32(json, string.concat(key, ".lastBlockId")),
            replayCommitment: vm.parseJsonBytes32(json, string.concat(key, ".replayCommitment")),
            blobHashesRoot: vm.parseJsonBytes32(json, string.concat(key, ".blobHashesRoot"))
        });
    }

    // These vectors cover the full integer widths independently of the admitted codec and batch limit.
    function testManifestABI() public view {
        string memory json = vm.readFile("../spec/testvectors/da/manifest-abi.json");
        for (uint256 i; i < 3; ++i) {
            string memory row = string.concat(".cases[", vm.toString(i), "]");
            string memory key = string.concat(row, ".manifest");
            bytes memory raw = vm.parseJsonBytes(json, string.concat(row, ".abi"));
            assertEq(raw.length, 256);
            BatchManifest memory m = readManifest(json, key);
            assertEq(abi.encode(m), raw);
            assertEq(metadataCommitment(m), vm.parseJsonBytes32(json, string.concat(row, ".metadataCommitment")));
            assertEq(batchId(m), vm.parseJsonBytes32(json, string.concat(row, ".batchID")));
            (uint32 codec, uint64 length) = unpackCodecAndLength(m.codecAndLength);
            assertEq(codec, vm.parseJsonUint(json, string.concat(key, ".daCodecVersion")));
            assertEq(length, vm.parseJsonUint(json, string.concat(key, ".encodedLength")));
            (uint64 start, uint64 end, uint64 first, uint64 last) = unpackRange(m.range);
            assertEq(start, vm.parseJsonUint(json, string.concat(key, ".startHeight")));
            assertEq(end, vm.parseJsonUint(json, string.concat(key, ".endHeight")));
            assertEq(first, vm.parseJsonUint(json, string.concat(key, ".startExecutionTime")));
            assertEq(last, vm.parseJsonUint(json, string.concat(key, ".endExecutionTime")));
        }
    }

    function testPublicationCalldata() public view {
        string memory calls = vm.readFile("../spec/testvectors/da/manifest-abi.json");
        string memory ranges = vm.readFile("../spec/testvectors/da/merkle-range.json");
        uint256[3] memory indices = [uint256(0), 7, 8];
        for (uint256 i; i < indices.length; ++i) {
            string memory row = string.concat(".publications[", vm.toString(i), "]");
            string memory input = string.concat(".boundaries[", vm.toString(indices[i]), "]");
            BatchManifest memory m = abi.decode(vm.parseJsonBytes(calls, string.concat(row, ".abi")), (BatchManifest));
            bytes32[] memory proof = vm.parseJsonBytes32Array(ranges, string.concat(input, ".proof"));
            uint32 offset = uint32(vm.parseJsonUint(ranges, string.concat(input, ".offset")));
            uint64 span = (uint64(vm.parseJsonUint(ranges, string.concat(input, ".total"))) << 32) | offset;
            assertEq(batchId(m), vm.parseJsonBytes32(calls, string.concat(row, ".batchID")));
            assertEq(span, vm.parseJsonUint(calls, string.concat(row, ".blobRange")));
            assertEq(
                abi.encodeCall(L1Settlement.publishDA, (m, offset, proof)),
                vm.parseJsonBytes(calls, string.concat(row, ".full"))
            );
            assertEq(
                abi.encodeCall(L1Settlement.publishDACompact, (metadataCommitment(m), span, proof)),
                vm.parseJsonBytes(calls, string.concat(row, ".compact"))
            );
        }
    }

    function testSignedHistoryVector() public view {
        string memory json = vm.readFile("../spec/testvectors/da/maximum-record-blobs.json");
        BatchManifest memory m = readManifest(json, ".Manifest");
        bytes32 expected = vm.parseJsonBytes32(json, ".Batch");
        assertEq(batchId(m), expected);
        bytes32[] memory hashes = vm.parseJsonBytes32Array(json, ".BlobVersionedHashes");
        assertEq(blobRoot(hashes), m.blobHashesRoot);
        (hashes[0], hashes[1]) = (hashes[1], hashes[0]);
        m.blobHashesRoot = blobRoot(hashes);
        assertNotEq(batchId(m), expected);
        BatchManifest memory reframed = readManifest(json, ".ReframedManifest");
        assertEq(blobRoot(vm.parseJsonBytes32Array(json, ".ReframedBlobVersionedHashes")), reframed.blobHashesRoot);
        assertEq(reframed.replayCommitment, m.replayCommitment);
        assertNotEq(batchId(reframed), expected);
    }

    function checkRange(bytes32 root, uint256 total, uint256 offset, uint256 count, bytes32[] calldata proof)
        external
        view
    {
        if (root != reconstructBlobRoot(total, offset, count, proof)) revert InvalidBlobRangeProof();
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
        for (uint256 row; row < 9; ++row) {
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
