// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @dev Commits to a contiguous consensus replay interval and the ordered blobs carrying its encoded bytes.
struct BatchManifest {
    bytes32 networkInstanceId;
    bytes32 settlementProfileId;
    bytes32 sourceProtocolProfileId;
    uint32 daCodecVersion;
    uint8 replayMode;
    bytes32 authListCommitment;
    uint64 startHeight;
    uint64 endHeight;
    bytes32 parentBlockId;
    bytes32 lastBlockId;
    bytes32 replayCommitment;
    uint64 encodedLength;
    bytes32[] blobVersionedHashes;
}

/// @dev Derive the domain-separated identifier of a manifest.
/// @param manifest Canonical batch descriptor.
/// @return Batch identifier.
function batchId(BatchManifest memory manifest) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_BATCH_V1"), manifest));
}

/// @dev Bind a transaction's ordered blob hashes to their starting position in a batch.
/// @param instance Settlement instance ID.
/// @param batch Batch identifier.
/// @param offset Zero-based starting blob index.
/// @param hashes Versioned hashes in transaction order.
/// @return Publication identifier.
function publicationId(bytes32 instance, bytes32 batch, uint32 offset, bytes32[] memory hashes) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_PUBLICATION_V1"), instance, batch, offset, hashes));
}
