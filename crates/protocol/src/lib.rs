//! Native Metis protocol types and height transitions.

pub use metis_native_state::NativePublicKey;

mod block;
pub mod bridge;
pub use block::{
    BlockID, BlockIDDomain, BlockSigningDomain, HeaderRoot, SignDigest, derive_block_id,
    derive_sign_digest,
};

mod decision_recovery;
pub use decision_recovery::DecisionRecovery;

mod signed_recovery;
pub use signed_recovery::{MAX_RECOVERY_SIGNATURE_BYTES, SignedRecoveryNotice};

mod recovery;
pub use recovery::{
    RecoveryNotice, RecoveryNoticeID, RecoveryNoticeIDDomain, RecoveryNoticeSigningDomain,
};

mod identity;
pub use identity::{
    ExecutionProfileID, Hash, NetworkInstanceID, Profile, ProtocolProfileID, keccak256,
};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ConsensusHeight(pub u64);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ExecutionHeight(pub u64);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Heights {
    pub h: ConsensusHeight,
    pub e: ExecutionHeight,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CommitResult {
    Normal,
    NoReveal,
    InvalidPayload,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct HeightOverflow;

impl Heights {
    pub fn genesis(g: ExecutionHeight) -> Self {
        Self {
            h: ConsensusHeight(0),
            e: g,
        }
    }

    pub fn slot_number(self) -> ConsensusHeight {
        self.h
    }

    pub fn next(self, result: CommitResult) -> Result<Self, HeightOverflow> {
        let h = ConsensusHeight(self.h.0.checked_add(1).ok_or(HeightOverflow)?);
        let e = match result {
            CommitResult::Normal => ExecutionHeight(self.e.0.checked_add(1).ok_or(HeightOverflow)?),
            CommitResult::NoReveal | CommitResult::InvalidPayload => self.e,
        };
        Ok(Self { h, e })
    }
}

pub mod execution_config;

pub use metis_native_state::reward_state;

pub use metis_da_fees as fees;
pub mod hub;
pub mod l1;
pub mod native;
pub mod normal;
pub mod payload;

/// Pure FIPS 204 ML-DSA-65 over the source profile's domain-separated digest.
pub fn verify_native_signature(key: &[u8], digest: &[u8; 32], signature: &[u8]) -> bool {
    use ml_dsa::{KeyInit, MlDsa65, Signature, Verifier, VerifyingKey};
    let Ok(key) = VerifyingKey::<MlDsa65>::new_from_slice(key) else {
        return false;
    };
    let Ok(signature) = Signature::<MlDsa65>::try_from(signature) else {
        return false;
    };
    key.verify(digest, &signature).is_ok()
}

pub const ML_DSA_65_ALGORITHM: u16 = 1;

pub fn native_key_id(network: [u8; 32], key: &[u8]) -> [u8; 32] {
    consensus_key_id(network, ML_DSA_65_ALGORITHM, key)
}

pub fn consensus_key_id(network: [u8; 32], algorithm: u16, key: &[u8]) -> [u8; 32] {
    keccak256(
        &[
            payload::domain(b"METIS_KEY_ID").as_slice(),
            &network,
            &algorithm.to_le_bytes(),
            key,
        ]
        .concat(),
    )
    .0
}
