// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @dev Eight static ABI words, 256 bytes. Publication and the DA Guest bind these exact
/// words to the BatchID, including the times of CL-only endpoints.
struct BatchManifest {
    /// @dev Identity of the Metis network whose records are carried.
    bytes32 networkInstanceId;
    /// @dev Word 1 has 20 zero bytes, BE32(DA codec version), BE64(encoded bytes before Blob padding).
    uint96 codecAndLength;
    /// @dev Commitment to the ordered historical signature obligations.
    bytes32 authListCommitment;
    /// @dev Four consecutive BE64 values. Inclusive start height, end height, start and end execution times.
    bytes32 range;
    /// @dev Consensus BlockID at the height immediately before the batch.
    bytes32 parentBlockId;
    /// @dev Consensus BlockID at the last height in the batch.
    bytes32 lastBlockId;
    /// @dev Rolling commitment to the ordered canonical unsigned replay inputs.
    bytes32 replayCommitment;
    /// @dev Position-bound Merkle root of the ordered Blob versioned hashes.
    bytes32 blobHashesRoot;
}

/// @dev The ABI encoder left-pads this 96-bit integer with twenty zero bytes.
function packCodecAndLength(uint32 daCodecVersion, uint64 encodedLength) pure returns (uint96) {
    return (uint96(daCodecVersion) << 64) | uint96(encodedLength);
}

/// @dev Read the two independent fields from the canonical uint96 ABI value.
function unpackCodecAndLength(uint96 word) pure returns (uint32 daCodecVersion, uint64 encodedLength) {
    // The high 32 bits are the codec and the low 64 bits are the encoded length.
    // forge-lint: disable-next-line(unsafe-typecast)
    return (uint32(word >> 64), uint64(word));
}

/// @dev Concatenate the four unsigned 64-bit fields in network byte order.
function packRange(uint64 startHeight, uint64 endHeight, uint64 startExecutionTime, uint64 endExecutionTime)
    pure
    returns (bytes32)
{
    return bytes32(
        (uint256(startHeight) << 192) | (uint256(endHeight) << 128) | (uint256(startExecutionTime) << 64)
            | uint256(endExecutionTime)
    );
}

/// @dev Each narrowing cast extracts exactly one 64-bit field. Check ordering and activation after decoding.
function unpackRange(bytes32 word)
    pure
    returns (uint64 startHeight, uint64 endHeight, uint64 startExecutionTime, uint64 endExecutionTime)
{
    uint256 value = uint256(word);
    // forge-lint: disable-next-line(unsafe-typecast)
    return (uint64(value >> 192), uint64(value >> 128), uint64(value >> 64), uint64(value));
}

/// @dev Hash seven inline words. The last word (Blob root) is bound separately.
function metadataCommitment(BatchManifest memory m) pure returns (bytes32) {
    return keccak256(
        abi.encode(
            keccak256("METIS_BATCH_METADATA_V1"),
            m.networkInstanceId,
            m.codecAndLength,
            m.authListCommitment,
            m.range,
            m.parentBlockId,
            m.lastBlockId,
            m.replayCommitment
        )
    );
}

function batchId(bytes32 metadata, bytes32 root) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_BATCH_V2"), metadata, root));
}

/// @dev Derive the domain-separated identifier of a manifest.
/// @param manifest Canonical batch descriptor.
/// @return Batch identifier.
function batchId(BatchManifest memory manifest) pure returns (bytes32) {
    return batchId(metadataCommitment(manifest), manifest.blobHashesRoot);
}
