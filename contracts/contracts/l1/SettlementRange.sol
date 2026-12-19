// SPDX-License-Identifier: MIT
pragma solidity 0.8.39;

/// @dev Execution Outbox commitment. When absent, the identity, root and count are zero.
struct OutboxCheckpoint {
    bool present;
    bytes32 identity;
    bytes32 root;
    uint64 count;
}

/// @dev Couples a consensus state with its execution state and Outbox checkpoint.
struct StateAnchor {
    uint64 consensusHeight;
    bytes32 consensusBlockID;
    bytes32 consensusStateRoot;
    uint64 executionHeight;
    bytes32 executionBlockHash;
    bytes32 executionStateRoot;
    OutboxCheckpoint outbox;
}

/// @dev One accepted range commits its ordered batches, actual proof configuration and post-state.
struct AcceptedRecord {
    bytes32 batchCommitment;
    bytes32 proofConfigHash;
    StateAnchor postAnchor;
}

/// @dev Inputs not directly available in Settlement storage. Each claim is proved as one
/// continuous execution using one history checkpoint and one Metis protocol version.
struct SettlementClaim {
    bytes32[] batches;
    /// @dev Four BE64 values in order: start and end heights, start and end execution times.
    bytes32 range;
    /// @dev First replay commitment unchanged, then fold each next commitment under METIS_REPLAYS_V1.
    bytes32 replayCommitment;
    bytes32 historyCheckpointID;
    StateAnchor post;
}

/// @dev Canonical 896-byte journal. The eight leading words are followed by the parent at
/// offset 256 and post at 576. Word 7 [192,224) binds the packed range and actual L1 bitmaps.
/// The DA Guest must derive the complete bitmaps from independently authenticated Blobs.
struct SettlementPublicValues {
    bytes32 network;
    bytes32 instance;
    bytes32 proofConfigHash;
    bytes32 scheduleCommitment;
    bytes32 batchCommitment;
    bytes32 replayCommitment;
    bytes32 rangePublicationCommitment;
    bytes32 historyCheckpointID;
    StateAnchor parent;
    StateAnchor post;
}

/// @dev Commit to domain, 32-byte count, and one 32-byte ID per Batch, in height order.
/// Even a singleton uses the full list encoding. There is no ABI offset before the count.
function batchCommitment(bytes32[] memory batches) pure returns (bytes32) {
    return keccak256(abi.encodePacked(keccak256("METIS_BATCHES_V2"), uint256(batches.length), batches));
}

/// @dev Standard ABI, including the dynamic array offset 96, its length and each uint256 word.
function rangePublicationCommitment(bytes32 range, uint256[] memory bitmaps) pure returns (bytes32) {
    return keccak256(abi.encode(keccak256("METIS_RANGE_PUBLICATION_V1"), range, bitmaps));
}

/// @dev Bind an accepted record to the network and settlement instance.
/// @param network Metis network instance ID.
/// @param instance Settlement instance ID.
/// @param r Accepted range, configuration hash and post-state.
/// @return Accepted record identifier.
function acceptedID(bytes32 network, bytes32 instance, AcceptedRecord memory r) pure returns (bytes32) {
    return keccak256(
        abi.encode(
            keccak256("METIS_ACCEPTED_V1"), network, instance, r.batchCommitment, r.proofConfigHash, r.postAnchor
        )
    );
}
