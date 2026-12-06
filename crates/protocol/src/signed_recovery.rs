use crate::RecoveryNotice;
use crate::signature::Signature;
use ssz_derive::{Decode, Encode};
use tree_hash_derive::TreeHash;

pub use crate::MAX_NATIVE_SIGNATURE_BYTES as MAX_RECOVERY_SIGNATURE_BYTES;

/// The §2.9.2 signed envelope. The schema bounds bytes independently of signer authorization.
#[derive(Debug, Default, PartialEq, Eq, Encode, Decode, TreeHash)]
pub struct SignedRecoveryNotice {
    notice: RecoveryNotice,
    signature: Signature,
}

impl SignedRecoveryNotice {
    pub fn new(notice: RecoveryNotice, signature: Signature) -> Self {
        Self { notice, signature }
    }

    pub fn notice(&self) -> &RecoveryNotice {
        &self.notice
    }

    pub fn original_height_validator_signature(&self) -> &[u8] {
        &self.signature
    }
}
