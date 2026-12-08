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

/// @dev Records the post-state of an accepted batch under its settlement profile.
struct AcceptedRecord {
    bytes32 batchID;
    bytes32 settlementProfileID;
    StateAnchor postAnchor;
}

/// @dev Public inputs passed to the verifier for a registered batch extending the current anchor.
struct SettlementPublicValues {
    bytes32 network;
    bytes32 instance;
    bytes32 profile;
    bytes32 batch;
    bytes32 replay;
    bytes32 openings;
    bytes32 historyCheckpointID;
    StateAnchor parent;
    StateAnchor post;
}

/// @dev KZG point opening for a single Ethereum blob.
struct Opening {
    bytes32 z;
    bytes32 y;
    bytes commitment;
    bytes proof;
}

/// @dev Ordered public commitment to a blob's versioned hash and opening coordinates.
struct OpeningPosition {
    uint32 index;
    bytes32 versionedHash;
    bytes32 z;
    bytes32 y;
}

/// @dev Bind an accepted record to the network and settlement instance.
/// @param network Metis network instance ID.
/// @param instance Settlement instance ID.
/// @param r Accepted batch, profile and post-state.
/// @return Accepted record identifier.
function acceptedID(bytes32 network, bytes32 instance, AcceptedRecord memory r) pure returns (bytes32) {
    return keccak256(
        abi.encode(keccak256("METIS_ACCEPTED_V1"), network, instance, r.batchID, r.settlementProfileID, r.postAnchor)
    );
}

/// @notice The ordered openings do not match the expected blobs or fail KZG verification.
error InvalidOpening();

/// @dev Derive the EIP-4844 versioned hashes in opening order.
// forge-lint: disable-next-item(require-revert-in-loop)
function openingHashes(Opening[] calldata openings) pure returns (bytes32[] memory hashes) {
    hashes = new bytes32[](openings.length);
    for (uint256 i; i < openings.length; ++i) {
        if (openings[i].commitment.length != 48) revert InvalidOpening();
        hashes[i] = bytes32(uint256(sha256(openings[i].commitment)) & (type(uint256).max >> 8)) | bytes32(bytes1(0x01));
    }
}

/// @dev Verify one point opening per blob through the Ethereum KZG point-evaluation precompile.
/// @param hashes Expected versioned hashes in batch order.
/// @param openings Commitments, coordinates and proofs in the same order.
/// @return Domain-separated commitment to the verified positions and coordinates.
// Each blob needs one successful precompile call. Both variable-length fields are checked to be 48 bytes.
// forge-lint: disable-next-item(calls-loop, encode-packed-collision, require-revert-in-loop)
function verifyOpenings(bytes32[] memory hashes, Opening[] calldata openings) view returns (bytes32) {
    if (openings.length != hashes.length) revert InvalidOpening();
    OpeningPosition[] memory positions = new OpeningPosition[](hashes.length);
    for (uint32 i; i < hashes.length; ++i) {
        Opening calldata o = openings[i];
        if (o.commitment.length != 48 || o.proof.length != 48) revert InvalidOpening();
        (bool ok, bytes memory output) =
            address(0x0a).staticcall(abi.encodePacked(hashes[i], o.z, o.y, o.commitment, o.proof));
        if (!ok || output.length != 64) revert InvalidOpening();
        (uint256 elements, uint256 modulus) = abi.decode(output, (uint256, uint256));
        if (elements != 4096 || modulus != 0x73eda753299d7d483339d80809a1d80553bda402fffe5bfeffffffff00000001) {
            revert InvalidOpening();
        }
        positions[i] = OpeningPosition(i, hashes[i], o.z, o.y);
    }
    return keccak256(abi.encode(keccak256("METIS_OPENINGS_V1"), positions));
}
