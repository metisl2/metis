// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

bytes32 constant BLOB_GROUP = keccak256("METIS_BLOB_GROUP_V1");
bytes32 constant BLOB_NODE = keccak256("METIS_BLOB_NODE_V1");
bytes32 constant BLOB_ROOT = keccak256("METIS_BLOB_ROOT_V1");

uint256 constant MAX_BATCH_BLOBS = 256;

uint256 constant BLOBS_PER_GROUP = 6;

error InvalidBlobRangeProof();

function groupLeaf(uint256 g, bytes32[] memory hashes, uint256 start, uint256 count) pure returns (bytes32) {
    bytes32[] memory words = new bytes32[](2 + count);
    words[0] = BLOB_GROUP;
    words[1] = bytes32(g);
    for (uint256 i; i < count; ++i) words[i + 2] = hashes[start + i];
    return keccak256(abi.encodePacked(words));
}

function packTotalAndGroupIndex(uint32 total, uint32 groupIndex) pure returns (uint64) {
    return (uint64(total) << 32) | uint64(groupIndex);
}

function unpackTotalAndGroupIndex(uint64 word) pure returns (uint32 total, uint32 groupIndex) {
    // forge-lint: disable-next-line(unsafe-typecast)
    return (uint32(word >> 32), uint32(word));
}

function blobRoot(bytes32[] memory hashes) pure returns (bytes32) {
    // Each batch must have a valid size, including when checked in a loop.
    // forge-lint: disable-next-line(require-revert-in-loop)
    if (hashes.length == 0 || hashes.length > MAX_BATCH_BLOBS) revert InvalidBlobRangeProof();
    uint256 width = (hashes.length + BLOBS_PER_GROUP - 1) / BLOBS_PER_GROUP;
    bytes32[] memory nodes = new bytes32[](width);
    for (uint256 i; i < width; ++i) {
        uint256 start = i * BLOBS_PER_GROUP;
        uint256 remaining = hashes.length - start;
        nodes[i] = groupLeaf(i, hashes, start, remaining < BLOBS_PER_GROUP ? remaining : BLOBS_PER_GROUP);
    }
    while (width > 1) {
        uint256 pairs = width >> 1;
        for (uint256 i; i < pairs; ++i) {
            nodes[i] = blobHash(BLOB_NODE, nodes[2 * i], nodes[2 * i + 1]);
        }
        if (width & 1 != 0) nodes[pairs] = nodes[width - 1];
        width = pairs + (width & 1);
    }
    return blobHash(BLOB_ROOT, bytes32(hashes.length), nodes[0]);
}

/// @dev The caller has checked N, group index and exact transaction size.
function groupProofRoot(uint256 total, uint256 i, bytes32 x, bytes32[] calldata proof) pure returns (bytes32) {
    uint256 cursor = 0;
    for (uint256 w = (total + BLOBS_PER_GROUP - 1) / BLOBS_PER_GROUP; w > 1; w = (w + 1) / 2) {
        if ((i ^ 1) < w) {
            // A missing sibling invalidates the entire proof.
            // forge-lint: disable-next-line(require-revert-in-loop)
            if (cursor == proof.length) revert InvalidBlobRangeProof();
            bytes32 sibling = proof[cursor++];
            x = i & 1 == 1 ? blobHash(BLOB_NODE, sibling, x) : blobHash(BLOB_NODE, x, sibling);
        }
        i >>= 1;
    }
    if (cursor != proof.length) revert InvalidBlobRangeProof();
    return blobHash(BLOB_ROOT, bytes32(total), x);
}

/// @dev Hash three ABI words using the temporary region at the free-memory pointer.
function blobHash(bytes32 domain, bytes32 left, bytes32 right) pure returns (bytes32 digest) {
    assembly ("memory-safe") {
        let ptr := mload(0x40)
        mstore(ptr, domain)
        mstore(add(ptr, 0x20), left)
        mstore(add(ptr, 0x40), right)
        digest := keccak256(ptr, 0x60)
    }
}
