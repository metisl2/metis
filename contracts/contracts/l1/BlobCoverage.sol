// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

bytes32 constant BLOB_LEAF = keccak256("METIS_BLOB_LEAF_V1");
bytes32 constant BLOB_NODE = keccak256("METIS_BLOB_NODE_V1");
bytes32 constant BLOB_ROOT = keccak256("METIS_BLOB_ROOT_V1");

uint256 constant MAX_BATCH_BLOBS = 256;

error InvalidBlobRangeProof();

function packTotalAndOffset(uint32 total, uint32 offset) pure returns (uint64) {
    return (uint64(total) << 32) | uint64(offset);
}

function unpackTotalAndOffset(uint64 word) pure returns (uint32 total, uint32 offset) {
    // forge-lint: disable-next-line(unsafe-typecast)
    return (uint32(word >> 32), uint32(word));
}

function blobRoot(bytes32[] memory hashes) pure returns (bytes32) {
    uint256 width = hashes.length;
    if (width == 0 || width > MAX_BATCH_BLOBS) revert InvalidBlobRangeProof();
    bytes32[] memory nodes = new bytes32[](width);
    for (uint256 i; i < width; ++i) {
        nodes[i] = blobHash(BLOB_LEAF, bytes32(i), hashes[i]);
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

struct BlobRange {
    uint256 offset;
    uint256 end;
    uint256 cursor;
}

/// @dev Reconstruct the count-bound root for a contiguous range against actual transaction Blob hashes.
/// The caller bounds total and checks that the indicated range consumes the entire transaction.
function reconstructBlobRoot(uint256 total, uint256 offset, uint256 count, bytes32[] calldata proof)
    view
    returns (bytes32)
{
    BlobRange memory range = BlobRange(offset, offset + count, 0);
    bytes32 tree = openBlobSubtree(range, proof, 0, total);
    if (range.cursor != proof.length) revert InvalidBlobRangeProof();
    return blobHash(BLOB_ROOT, bytes32(total), tree);
}

/// @dev Consume one sibling per disjoint subtree, including an irregular right tail.
function openBlobSubtree(BlobRange memory range, bytes32[] calldata proof, uint256 left, uint256 right)
    view
    returns (bytes32)
{
    if (right <= range.offset || left >= range.end) {
        if (range.cursor == proof.length) revert InvalidBlobRangeProof();
        return proof[range.cursor++];
    }
    if (right - left == 1) return blobHash(BLOB_LEAF, bytes32(left), blobhash(left - range.offset));
    // For 2..256 leaves, spread the top bit of n-1 through its lower bits.
    // Removing those lower bits gives the largest power of two below n.
    uint256 x = right - left - 1;
    x |= x >> 1;
    x |= x >> 2;
    x |= x >> 4;
    uint256 mid = left + (x - (x >> 1));
    bytes32 lower = openBlobSubtree(range, proof, left, mid);
    bytes32 upper = openBlobSubtree(range, proof, mid, right);
    return blobHash(BLOB_NODE, lower, upper);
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
