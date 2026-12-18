//! ABI consumed by the range verifier and by the independent Accepted record verifier.
use alloy_primitives::{B256, U256, keccak256};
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
        uint64 start,
        uint64 end,
        bytes32 indexed accepted,
        bytes32 indexed batchCommitment,
        bytes32[] batches,
        StateAnchor parent,
        StateAnchor post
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

/// Domain of the commitment to the Batch IDs of one settlement, and fold tag
/// of their replay commitments (`SettlementRange.sol`).
pub const BATCHES_TAG: &[u8] = b"METIS_BATCHES_V2";
pub const REPLAYS_TAG: &[u8] = b"METIS_REPLAYS_V1";

/// Commitment to the ordered Batch IDs of one settlement, the `batch` the
/// proof `L1Settlement.acceptRange` verifies commits (`batchCommitment`):
/// `keccak256(keccak256(BATCHES_TAG) ‖ n ‖ id_0 ‖ … ‖ id_{n-1})`, the number
/// `n` as a 32-byte big-endian word. The number makes the encoding injective:
/// two lists commit to the same value only if they are the same list, and
/// the commitment to one Batch is not its ID. `None` for no Batches.
pub fn batch_commitment(ids: &[B256]) -> Option<B256> {
    if ids.is_empty() {
        return None;
    }
    let mut preimage = Vec::with_capacity((2 + ids.len()) * 32);
    preimage.extend_from_slice(keccak256(BATCHES_TAG).as_slice());
    preimage.extend_from_slice(&U256::from(ids.len()).to_be_bytes::<32>());
    for id in ids {
        preimage.extend_from_slice(id.as_slice());
    }
    Some(keccak256(preimage))
}

/// Commitment to the ordered replay commitments of one settlement, as the
/// proof `L1Settlement.acceptRange` verifies commits `replay`: the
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
        assert_eq!(chain_digest(REPLAYS_TAG, &[]), None);
        assert_eq!(chain_digest(REPLAYS_TAG, &[a]), Some(a));
        // `chainDigest(REPLAYS_TAG, keccak256("a"), keccak256("b"))`, also pinned in L1Settlement.t.sol.
        assert_eq!(
            chain_digest(REPLAYS_TAG, &[a, b]),
            Some(b256!(
                "56ffcc711787e70fa38f1f9209aeda3b140a085b24ffecfd7fc8e4ab1adabc41"
            ))
        );
    }

    /// `batchCommitment` of `keccak256("a")`, `keccak256("b")` and
    /// `keccak256("c")`, also pinned in L1Settlement.t.sol.
    #[test]
    fn batch_commitment_matches_solidity() {
        let (a, b, c) = (keccak256(b"a"), keccak256(b"b"), keccak256(b"c"));
        assert_eq!(batch_commitment(&[]), None);
        let one = b256!("5469d76be6d9a0e13088bf492ce06ccb1e5a996df35b4309ceaee9e16f0f23a2");
        let two = b256!("6cc7b7ece8b5d04cf287c35347a02dffb475abdcd1aea7e4a32ec2e38eef6dc8");
        let three = b256!("4aac8551ee2bd83f6ca4265387cbfb3f604f15d817ecd26c62bb081492d08460");
        assert_eq!(batch_commitment(&[a]), Some(one));
        assert_eq!(batch_commitment(&[a, b]), Some(two));
        assert_eq!(batch_commitment(&[a, b, c]), Some(three));
        // The commitment to one Batch is not its ID, and no commitment
        // stands in a list for the Batches it commits to.
        assert_ne!(one, a);
        assert_ne!(batch_commitment(&[two, c]), Some(three));
        assert_ne!(batch_commitment(&[three]), Some(three));
        assert_ne!(batch_commitment(&[b, a]), Some(two));
    }
}
