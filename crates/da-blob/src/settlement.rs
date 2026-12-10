//! Development ABI consumed by the range verifier and by the independent Accepted record verifier.
use alloy_primitives::{B256, keccak256};
use alloy_sol_types::{SolValue, sol};

sol! {
    struct OutboxCheckpoint {
        bool present;
        bytes32 identity;
        bytes32 root;
        uint64 count;
    }
    struct StateAnchor {
        uint64 consensusHeight;
        bytes32 consensusBlockID;
        bytes32 consensusStateRoot;
        uint64 executionHeight;
        bytes32 executionBlockHash;
        bytes32 executionStateRoot;
        OutboxCheckpoint outbox;
    }
    event RangeAccepted(
        uint64 start, uint64 end, bytes32 indexed accepted, bytes32 indexed batch, StateAnchor parent, StateAnchor post
    );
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
    struct OpeningPosition {
        uint32 index;
        bytes32 versionedHash;
        bytes32 z;
        bytes32 y;
    }
}

impl SettlementPublicValues {
    pub fn accepted_id(&self) -> B256 {
        keccak256(
            (
                keccak256(b"METIS_ACCEPTED_V1"),
                self.network,
                self.instance,
                self.batch,
                self.profile,
                self.post.clone(),
            )
                .abi_encode_params(),
        )
    }
}

pub fn opening_digest(positions: &[OpeningPosition]) -> B256 {
    keccak256((keccak256(b"METIS_OPENINGS_V1"), positions).abi_encode_params())
}

/// Canonical L1 calldata record for an EIP-4844 point opening.
pub fn pack_opening(z: B256, y: B256, commitment: &[u8; 48], proof: &[u8; 48]) -> [u8; 160] {
    let mut opening = [0; 160];
    opening[..32].copy_from_slice(z.as_slice());
    opening[32..64].copy_from_slice(y.as_slice());
    opening[64..112].copy_from_slice(commitment);
    opening[112..].copy_from_slice(proof);
    opening
}
