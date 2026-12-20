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
    packTotalAndOffset,
    unpackTotalAndOffset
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
            uint32 total = uint32(vm.parseJsonUint(ranges, string.concat(input, ".total")));
            uint64 span = packTotalAndOffset(total, offset);
            assertEq(total, vm.parseJsonUint(calls, string.concat(row, ".total")));
            assertEq(offset, vm.parseJsonUint(calls, string.concat(row, ".offset")));
            assertEq(
                vm.parseJsonUint(ranges, string.concat(input, ".count")),
                vm.parseJsonUint(calls, string.concat(row, ".count"))
            );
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
        assertEq(batchId(reframed), 0xe9ad90897d97b2306204d6149c690d1b0a1930a1084610f683aae7b651bb7e95);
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
        uint256 rows = vm.parseJsonArrayLength(v, ".boundaries");
        bool maximum;
        for (uint256 row; row < rows; ++row) {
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
            if (total == 193 && offset == 127 && count == 2) {
                assertEq(proof.length, 14);
                maximum = true;
            }
            if (total == 6 || (total == 7 && offset == 3)) {
                part[count - 1] ^= bytes32(uint256(1));
                vm.blobhashes(part);
                vm.expectRevert(InvalidBlobRangeProof.selector);
                this.checkRange(root, total, offset, count, proof);
                if (total == 7) {
                    part[count - 1] = hashes[offset + count - 1];
                    vm.blobhashes(part);
                    (proof[0], proof[1]) = (proof[1], proof[0]);
                    vm.expectRevert(InvalidBlobRangeProof.selector);
                    this.checkRange(root, total, offset, count, proof);
                }
            }
        }
        assertTrue(maximum);
    }

    function testTotalAndOffsetEncoding() public pure {
        assertEq(packTotalAndOffset(1, 0), 0x0000000100000000);
        assertEq(packTotalAndOffset(12, 6), 0x0000000c00000006);
        assertEq(packTotalAndOffset(256, 255), 0x00000100000000ff);
    }

    function testFuzzTotalAndOffset(uint32 total, uint32 offset) public pure {
        (uint32 t, uint32 o) = unpackTotalAndOffset(packTotalAndOffset(total, offset));
        assertEq(t, total);
        assertEq(o, offset);
    }

    function testIrregularSibling() public {
        bytes32[] memory hashes = new bytes32[](7);
        for (uint256 i; i < 7; ++i) hashes[i] = bytes32((1 << 248) + i);
        bytes32[] memory part = new bytes32[](4);
        for (uint256 i; i < 4; ++i) part[i] = hashes[i];
        vm.blobhashes(part);
        bytes32[] memory split = new bytes32[](2);
        split[0] = keccak256(
            abi.encode(
                BLOB_NODE,
                keccak256(abi.encode(BLOB_LEAF, uint32(4), hashes[4])),
                keccak256(abi.encode(BLOB_LEAF, uint32(5), hashes[5]))
            )
        );
        split[1] = keccak256(abi.encode(BLOB_LEAF, uint32(6), hashes[6]));
        bytes32[] memory proof = new bytes32[](1);
        proof[0] = keccak256(abi.encode(BLOB_NODE, split[0], split[1]));
        bytes32 root = blobRoot(hashes);
        this.checkRange(root, 7, 0, 4, proof);
        vm.expectRevert(InvalidBlobRangeProof.selector);
        this.checkRange(root, 7, 0, 4, split);
        // The original three-position vector bound a different tree to these same leaves.
        part = new bytes32[](2);
        part[0] = hashes[0];
        part[1] = hashes[1];
        vm.blobhashes(part);
        proof[0] = keccak256(abi.encode(BLOB_LEAF, uint32(2), hashes[2]));
        vm.expectRevert(InvalidBlobRangeProof.selector);
        this.checkRange(0x4ccfa982268d98f74444933dcf17a3446aa5c150242aff9f49d96caf0395a16b, 3, 0, 2, proof);
    }
}
