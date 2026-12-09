// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @dev Commits to a contiguous consensus replay interval and the ordered blobs carrying its encoded bytes.
struct BatchManifest {
    /// @dev Identity of the Metis network whose records are carried.
    bytes32 networkInstanceId;
    /// @dev Codec version for decoding the batch stream.
    uint32 daCodecVersion;
    /// @dev Commitment to the ordered historical signature obligations.
    bytes32 authListCommitment;
    /// @dev First consensus height in the batch, inclusive.
    uint64 startHeight;
    /// @dev Last consensus height in the batch, inclusive.
    uint64 endHeight;
    /// @dev Consensus BlockID at the height immediately before the batch.
    bytes32 parentBlockId;
    /// @dev Consensus BlockID at the last height in the batch.
    bytes32 lastBlockId;
    /// @dev Rolling commitment to the ordered canonical unsigned replay inputs.
    bytes32 replayCommitment;
    /// @dev Length of the encoded batch stream in bytes before Blob padding.
    uint64 encodedLength;
    /// @dev Position-bound Merkle root of the ordered Blob versioned hashes.
    bytes32 blobHashesRoot;
}

/// @dev Derive the domain-separated identifier of a manifest.
/// @param manifest Canonical batch descriptor.
/// @return Batch identifier.
function batchId(BatchManifest memory manifest) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_BATCH_V1"), manifest));
}
