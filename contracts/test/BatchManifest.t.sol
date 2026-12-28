// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

import {GroupVectors} from "./GroupVectors.sol";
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
    groupProofRoot,
    InvalidBlobRangeProof,
    groupLeaf,
    packTotalAndGroupIndex,
    unpackTotalAndGroupIndex
} from "../contracts/l1/BlobCoverage.sol";

/// @dev Checks batch identifiers and Blob ranges against shared vectors.
contract BatchManifestTest is GroupVectors {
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
        string memory ranges = vm.readFile("../spec/testvectors/da/merkle-group.json");
        for (uint256 i; i < 4; ++i) {
            string memory row = string.concat(".publications[", vm.toString(i), "]");
            BatchManifest memory m = abi.decode(vm.parseJsonBytes(calls, string.concat(row, ".abi")), (BatchManifest));
            uint32 g = uint32(vm.parseJsonUint(calls, string.concat(row, ".groupIndex")));
            uint32 total = uint32(vm.parseJsonUint(calls, string.concat(row, ".total")));
            bytes32[] memory proof = vectorProof(ranges, total, g);
            uint64 span = packTotalAndGroupIndex(total, g);
            assertEq(vm.parseJsonUint(calls, string.concat(row, ".offset")), 6 * g);
            assertEq(vm.parseJsonUint(calls, string.concat(row, ".count")), total - 6 * g < 6 ? total - 6 * g : 6);
            assertEq(batchId(m), vm.parseJsonBytes32(calls, string.concat(row, ".batchID")));
            assertEq(span, vm.parseJsonUint(calls, string.concat(row, ".totalAndGroupIndex")));
            assertEq(
                abi.encodeCall(L1Settlement.publishDA, (m, g, proof)),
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
        assertEq(hashes.length, 1);
        BatchManifest memory reframed = readManifest(json, ".ReframedManifest");
        assertEq(blobRoot(vm.parseJsonBytes32Array(json, ".ReframedBlobVersionedHashes")), reframed.blobHashesRoot);
        assertEq(reframed.replayCommitment, m.replayCommitment);
        assertEq(batchId(reframed), vm.parseJsonBytes32(json, ".ReframedBatch"));
        assertNotEq(batchId(reframed), expected);
    }

    function testNormalGroupOrder() public view {
        string memory json = vm.readFile("../spec/testvectors/da/normal-record-blobs.json");
        BatchManifest memory m = readManifest(json, ".Manifest");
        bytes32 expected = vm.parseJsonBytes32(json, ".Batch");
        assertEq(batchId(m), expected);
        bytes32[] memory hashes = vm.parseJsonBytes32Array(json, ".BlobVersionedHashes");
        assertEq(hashes.length, 9);
        assertEq(blobRoot(hashes), m.blobHashesRoot);
        (hashes[0], hashes[6]) = (hashes[6], hashes[0]);
        m.blobHashesRoot = blobRoot(hashes);
        assertNotEq(batchId(m), expected);
    }

    function checkProof(bytes32 root, uint256 total, uint256 g, bytes32 leaf, bytes32[] calldata proof) external pure {
        if (groupProofRoot(total, g, leaf, proof) != root) revert InvalidBlobRangeProof();
    }

    function testGroupVectors() public {
        string memory v = vm.readFile("../spec/testvectors/da/merkle-group.json");
        bytes32[] memory samples = vm.parseJsonBytes32Array(v, ".hashes");
        uint256 rows = vm.parseJsonArrayLength(v, ".cases");
        for (uint256 row; row < rows; ++row) {
            string memory key = string.concat(".cases[", vm.toString(row), "]");
            uint256 total = vm.parseJsonUint(v, string.concat(key, ".total"));
            uint256 g = vm.parseJsonUint(v, string.concat(key, ".groupIndex"));
            uint256 offset = vm.parseJsonUint(v, string.concat(key, ".offset"));
            uint256 count = vm.parseJsonUint(v, string.concat(key, ".count"));
            bytes32 root = vm.parseJsonBytes32(v, string.concat(key, ".root"));
            bytes32[] memory proof = vm.parseJsonBytes32Array(v, string.concat(key, ".proof"));
            bytes32[] memory hashes = new bytes32[](total);
            for (uint256 i; i < total; ++i) hashes[i] = samples[i];
            assertEq(blobRoot(hashes), root);
            bytes32 leaf = groupLeaf(g, hashes, offset, count);
            assertEq(leaf, vm.parseJsonBytes32(v, string.concat(key, ".leaf")));
            this.checkProof(root, total, g, leaf, proof);
            if (proof.length > 1) {
                (proof[0], proof[1]) = (proof[1], proof[0]);
                vm.expectRevert(InvalidBlobRangeProof.selector);
                this.checkProof(root, total, g, leaf, proof);
            }
        }
    }

    function testFuzzTotalAndGroupIndex(uint32 total, uint32 g) public pure {
        (uint32 t, uint32 index) = unpackTotalAndGroupIndex(packTotalAndGroupIndex(total, g));
        assertEq(t, total);
        assertEq(index, g);
    }
}
