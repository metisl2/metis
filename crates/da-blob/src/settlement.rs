//! ABI consumed by the range verifier and by the independent Accepted record verifier.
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
        bytes32 historyCheckpointID;
        StateAnchor parent;
        StateAnchor post;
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

/// Fold tags of the per-Batch IDs and replay commitments of one settlement
/// (`SettlementRange.sol`).
pub const BATCHES_TAG: &[u8] = b"METIS_BATCHES_V1";
pub const REPLAYS_TAG: &[u8] = b"METIS_REPLAYS_V1";

/// Commitment to the ordered per-Batch values of one settlement, as the
/// proof `L1Settlement.acceptRange` verifies commits `batch` and `replay`: the
/// first value itself, then `keccak256(abi.encode(keccak256(tag), previous, next))`
/// for each further value. `None` for no Batches.
pub fn chain_digest(tag: &[u8], values: &[B256]) -> Option<B256> {
    let (first, rest) = values.split_first()?;
    let tag = keccak256(tag);
    Some(rest.iter().fold(*first, |previous, next| {
        keccak256((tag, previous, *next).abi_encode_params())
    }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloy_primitives::b256;

    #[test]
    fn chain_digest_matches_solidity() {
        let (a, b) = (keccak256(b"a"), keccak256(b"b"));
        assert_eq!(chain_digest(BATCHES_TAG, &[]), None);
        assert_eq!(chain_digest(BATCHES_TAG, &[a]), Some(a));
        // `chainDigest(tag, keccak256("a"), keccak256("b"))`, also pinned in L1Settlement.t.sol.
        for (tag, expected) in [
            (
                BATCHES_TAG,
                b256!("b3fcca22893900f3105818da6f3f3bd5d9870650ab79b6370735ea50116663d1"),
            ),
            (
                REPLAYS_TAG,
                b256!("56ffcc711787e70fa38f1f9209aeda3b140a085b24ffecfd7fc8e4ab1adabc41"),
            ),
        ] {
            assert_eq!(chain_digest(tag, &[a, b]), Some(expected));
        }
        let c = keccak256(b"c");
        assert_eq!(
            chain_digest(BATCHES_TAG, &[a, b, c]),
            chain_digest(
                BATCHES_TAG,
                &[chain_digest(BATCHES_TAG, &[a, b]).unwrap(), c]
            )
        );
    }
}
