use crate::{SignedRecoveryNotice, key_reveal::KeyRevealFaultLocator};
use ssz::{Decode, DecodeError, SszDecoderBuilder};
use ssz_derive::{Decode, Encode};
use tree_hash::{Hash256, PackedEncoding, TreeHash, TreeHashType};
use tree_hash_derive::TreeHash;

#[derive(Debug, PartialEq, Eq, Decode, Encode, TreeHash)]
pub(crate) struct NoticeWithFault<N: Decode + ssz::Encode + TreeHash> {
    notice: N,
    fault: KeyRevealFaultLocator,
}

#[derive(Debug, PartialEq, Eq, Decode, Encode)]
#[ssz(enum_behaviour = "union")]
pub(crate) enum DecisionEvidence<N: Decode + ssz::Encode + TreeHash> {
    None([u8; 0]),
    Notice(N),
    Fault(KeyRevealFaultLocator),
    NoticeFault(NoticeWithFault<N>),
}

impl<N: Decode + ssz::Encode + TreeHash> Default for DecisionEvidence<N> {
    fn default() -> Self {
        Self::None([])
    }
}

impl<N: Decode + ssz::Encode + TreeHash> DecisionEvidence<N> {
    pub(crate) fn from_parts(notice: Option<N>, fault: Option<KeyRevealFaultLocator>) -> Self {
        match (notice, fault) {
            (None, None) => Self::None([]),
            (Some(notice), None) => Self::Notice(notice),
            (None, Some(fault)) => Self::Fault(fault),
            (Some(notice), Some(fault)) => Self::NoticeFault(NoticeWithFault { notice, fault }),
        }
    }

    pub(crate) fn notice(&self) -> Option<&N> {
        match self {
            Self::Notice(notice) | Self::NoticeFault(NoticeWithFault { notice, .. }) => {
                Some(notice)
            }
            _ => None,
        }
    }

    pub(crate) fn fault(&self) -> Option<&KeyRevealFaultLocator> {
        match self {
            Self::Fault(fault) | Self::NoticeFault(NoticeWithFault { fault, .. }) => Some(fault),
            _ => None,
        }
    }

    pub(crate) fn root(&self) -> Hash256 {
        let (selector, root) = match self {
            Self::None(_) => (0, Hash256::ZERO),
            Self::Notice(notice) => (1, notice.tree_hash_root()),
            Self::Fault(fault) => (2, fault.tree_hash_root()),
            Self::NoticeFault(both) => (3, both.tree_hash_root()),
        };
        tree_hash::mix_in_selector(&root, selector).expect("valid decision evidence selector")
    }
}

/// Recovery fields of a final result body, with the round and notice bound at construction.
#[derive(Debug, Default, PartialEq, Eq, Encode)]
pub struct DecisionRecovery {
    decision_recovery_round: u64,
    evidence: DecisionEvidence<SignedRecoveryNotice>,
}

impl DecisionRecovery {
    pub fn new(round: u64, notice: Option<SignedRecoveryNotice>) -> Result<Self, DecodeError> {
        Self::with_evidence(round, DecisionEvidence::from_parts(notice, None))
    }

    pub(crate) fn with_evidence(
        round: u64,
        evidence: DecisionEvidence<SignedRecoveryNotice>,
    ) -> Result<Self, DecodeError> {
        match (round, evidence.notice()) {
            (0, None) => {}
            (0, Some(_)) => {
                return Err(DecodeError::BytesInvalid(
                    "round zero carries a recovery notice".into(),
                ));
            }
            (_, None) => {
                return Err(DecodeError::BytesInvalid(
                    "missing recovery notice for positive round".into(),
                ));
            }
            (_, Some(n)) if n.notice().recovery_round != round => {
                return Err(DecodeError::BytesInvalid(
                    "recovery notice round differs from decision round".into(),
                ));
            }
            _ => {}
        }
        if evidence.fault().is_some_and(|fault| !fault.valid()) {
            return Err(DecodeError::BytesInvalid(
                "invalid key reveal fault locator".into(),
            ));
        }
        Ok(Self {
            decision_recovery_round: round,
            evidence,
        })
    }

    pub fn decision_recovery_round(&self) -> u64 {
        self.decision_recovery_round
    }

    pub fn actual_recovery_notice(&self) -> Option<&SignedRecoveryNotice> {
        self.evidence.notice()
    }

    pub fn key_reveal_fault(&self) -> Option<&KeyRevealFaultLocator> {
        self.evidence.fault()
    }
}

impl Decode for DecisionRecovery {
    fn is_ssz_fixed_len() -> bool {
        false
    }

    fn from_ssz_bytes(bytes: &[u8]) -> Result<Self, DecodeError> {
        let mut builder = SszDecoderBuilder::new(bytes);
        builder.register_type::<u64>()?;
        builder.register_type::<DecisionEvidence<SignedRecoveryNotice>>()?;
        let mut decoder = builder.build()?;
        Self::with_evidence(decoder.decode_next()?, decoder.decode_next()?)
    }
}

impl TreeHash for DecisionRecovery {
    fn tree_hash_type() -> TreeHashType {
        TreeHashType::Container
    }

    fn tree_hash_packed_encoding(&self) -> PackedEncoding {
        unreachable!("containers are not packed")
    }

    fn tree_hash_packing_factor() -> usize {
        unreachable!("containers are not packed")
    }

    fn tree_hash_root(&self) -> Hash256 {
        let fields = [
            self.decision_recovery_round.tree_hash_root().0,
            self.evidence.root().0,
        ];
        tree_hash::merkle_root(fields.as_flattened(), fields.len())
    }
}
