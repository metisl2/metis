use ssz_derive::{Decode, Encode};
use tree_hash_derive::TreeHash;

/// Unsigned §2.9.2 container in the development SSZ schema.
#[derive(Debug, Clone, Default, PartialEq, Eq, Encode, Decode, TreeHash)]
#[cfg_attr(test, derive(serde::Deserialize), serde(rename_all = "PascalCase"))]
pub struct RecoveryNotice {
    pub network_instance_id: [u8; 32],
    pub h: u64,
    pub parent_consensus_block_id: [u8; 32],
    pub auction_id: [u8; 32],
    pub selection_id: [u8; 32],
    pub source_protocol_profile_id: [u8; 32],
    pub recovery_round: u64,
    pub notice_time: u64,
    pub window_start: u64,
    pub reveal_deadline: u64,
    pub frozen_recovery_parameters_id: [u8; 32],
    pub reason_code: u16,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct RecoveryNoticeID(pub crate::Hash);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct RecoveryNoticeIDDomain(pub crate::Hash);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct RecoveryNoticeSigningDomain(pub crate::Hash);

impl RecoveryNotice {
    pub fn id(&self, domain: RecoveryNoticeIDDomain) -> RecoveryNoticeID {
        RecoveryNoticeID(self.digest(domain.0))
    }

    pub fn sign_digest(&self, domain: RecoveryNoticeSigningDomain) -> crate::SignDigest {
        crate::SignDigest(self.digest(domain.0))
    }

    fn digest(&self, domain: crate::Hash) -> crate::Hash {
        use tree_hash::TreeHash;
        crate::identity::hash_root_with_domain(crate::Hash(self.tree_hash_root().0), domain)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloy_primitives::hex;
    use ssz::{Decode, Encode};
    use std::collections::BTreeMap;
    use tree_hash::TreeHash;

    #[derive(serde::Deserialize)]
    struct Vectors {
        valid: Vec<Case>,
        invalid: BTreeMap<String, String>,
    }

    #[derive(serde::Deserialize)]
    struct Case {
        name: String,
        fields: RecoveryNotice,
        ssz: String,
        root: String,
    }

    #[test]
    fn shared_vectors() {
        let vectors: Vectors = serde_json::from_str(include_str!(
            "../../../spec/testvectors/recovery_notice.json"
        ))
        .unwrap();
        for case in vectors.valid {
            let raw = hex::decode(&case.ssz).unwrap();
            assert_eq!(
                RecoveryNotice::from_ssz_bytes(&raw).unwrap(),
                case.fields,
                "{}",
                case.name
            );
            assert_eq!(case.fields.as_ssz_bytes(), raw, "{}", case.name);
            assert_eq!(
                hex::encode(case.fields.tree_hash_root()),
                case.root,
                "{}",
                case.name
            );
        }
        for (name, input) in vectors.invalid {
            let wire = hex::decode(input).unwrap();
            assert_eq!(
                RecoveryNotice::from_ssz_bytes(&wire).unwrap_err(),
                ssz::DecodeError::InvalidByteLength {
                    len: wire.len(),
                    expected: <RecoveryNotice as Decode>::ssz_fixed_len()
                },
                "{name}"
            );
        }
    }
}
