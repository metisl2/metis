// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

bytes32 constant BLOB_LEAF = keccak256("METIS_BLOB_LEAF_V1");
bytes32 constant BLOB_PAD = keccak256("METIS_BLOB_PAD_V1");
bytes32 constant BLOB_NODE = keccak256("METIS_BLOB_NODE_V1");
bytes32 constant BLOB_ROOT = keccak256("METIS_BLOB_ROOT_V1");

// Shortcut common padding intervals when the entire subtree is above the real leaves.
// The constants are the roots of the canonical indexed padding over each half-open interval.
bytes32 constant PADDING_144_TO_160 = 0xf0351cae74d2105f1f2cde20eea2669d386a31bd7cb55f370d5bf27b671f7a67;
bytes32 constant PADDING_160_TO_192 = 0x2049385a06595772a53a35a9d1474a0a99f0c73dc9ed8651f32fea6301b95553;
bytes32 constant PADDING_192_TO_256 = 0x93ed101869f6e26b9bcd57490fa2e4a305855b4e03138ae8a922881d05482c4b;

error InvalidBlobRangeProof();

function treeWidth(uint256 count) pure returns (uint256 width) {
    width = 1;
    while (width < count) width <<= 1;
}

function blobRoot(bytes32[] memory hashes) pure returns (bytes32) {
    uint256 width = treeWidth(hashes.length);
    bytes32[] memory nodes = new bytes32[](width);
    for (uint256 i; i < width; ++i) {
        nodes[i] = i < hashes.length ? blobHash(BLOB_LEAF, bytes32(i), hashes[i]) : blobPadding(i);
    }
    while (width > 1) {
        width >>= 1;
        for (uint256 i; i < width; ++i) {
            nodes[i] = blobHash(BLOB_NODE, nodes[2 * i], nodes[2 * i + 1]);
        }
    }
    return blobHash(BLOB_ROOT, bytes32(hashes.length), nodes[0]);
}

struct BlobRange {
    uint256 total;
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
    BlobRange memory range = BlobRange(total, offset, offset + count, 0);
    bytes32 tree = openBlobSubtree(range, proof, 0, treeWidth(total));
    if (range.cursor != proof.length) revert InvalidBlobRangeProof();
    return blobHash(BLOB_ROOT, bytes32(total), tree);
}

/// @dev Only disjoint all-real subtrees may be supplied opaquely. Reconstruct every padding leaf.
function openBlobSubtree(BlobRange memory range, bytes32[] calldata proof, uint256 left, uint256 right)
    view
    returns (bytes32)
{
    if (right <= range.total && (right <= range.offset || left >= range.end)) {
        if (range.cursor == proof.length) revert InvalidBlobRangeProof();
        return proof[range.cursor++];
    }
    if (left >= range.total) return paddingSubtree(left, right - left);
    if (right - left == 1) return blobHash(BLOB_LEAF, bytes32(left), blobhash(left - range.offset));
    uint256 mid = (left + right) >> 1;
    bytes32 lower = openBlobSubtree(range, proof, left, mid);
    bytes32 upper = openBlobSubtree(range, proof, mid, right);
    return blobHash(BLOB_NODE, lower, upper);
}

/// @dev The interval is a power-of-two subtree entirely above the real leaves.
function paddingSubtree(uint256 start, uint256 width) pure returns (bytes32) {
    if (width == 1) return blobPadding(start);
    if (start == 144 && width == 16) return PADDING_144_TO_160;
    if (start == 160 && width == 32) return PADDING_160_TO_192;
    if (start == 192 && width == 64) return PADDING_192_TO_256;
    uint256 half = width >> 1;
    return blobHash(BLOB_NODE, paddingSubtree(start, half), paddingSubtree(start + half, half));
}

/// @dev Hash two ABI words in scratch memory.
function blobPadding(uint256 index) pure returns (bytes32 digest) {
    bytes32 domain = BLOB_PAD;
    assembly ("memory-safe") {
        mstore(0, domain)
        mstore(0x20, index)
        digest := keccak256(0, 0x40)
    }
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
