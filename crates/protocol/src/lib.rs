//! Native Metis protocol types and height transitions.

pub mod proof_artifact;
mod signature;
pub mod signature_batch;

pub use signature::{
    KeyRecord, MAX_NATIVE_SIGNATURE_BYTES, ML_DSA_65_ALGORITHM, SignaturePolicy, SigningKey,
};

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
pub mod key_reveal;
pub mod l1;
pub mod native;
pub mod normal;
pub mod payload;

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

pub use signature::public_key_size;
