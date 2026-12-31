//! Public journal and native relation for the external Signature Guest.
use crate::{
    Hash, HeaderRoot, ProtocolVersion, SignaturePolicy, SignatureProofVersion, SigningKey,
    derive_block_id,
    key_reveal::{KeyRevealSidecar, MAX_KEY_REVEALS_PER_CANDIDATE},
    normal::{MAX_REPLAY_SIGNATURE_COUNT, ReplayInputs},
    signature::verify_ml_dsa_65,
};
use alloy_primitives::{B256, Keccak256, keccak256};
use anyhow::{Context, Result, ensure};
use ml_dsa::{MlDsa65, VerifyingKey};
use tree_hash::TreeHash;

pub const SIGNATURE_PUBLIC_VALUES_BYTES: usize = 152;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct SignaturePublicValues {
    pub network_instance_id: B256,
    pub protocol_version: ProtocolVersion,
    pub signature_proof_version: SignatureProofVersion,
    pub start_height: u64,
    pub end_height: u64,
    pub parent_block_id: B256,
    pub last_block_id: B256,
    pub auth_list_commitment: B256,
}

impl SignaturePublicValues {
    pub fn encode(self) -> [u8; SIGNATURE_PUBLIC_VALUES_BYTES] {
        let mut out = [0; SIGNATURE_PUBLIC_VALUES_BYTES];
        out[0..32].copy_from_slice(&self.network_instance_id.0);
        out[32..36].copy_from_slice(&self.protocol_version.0.to_be_bytes());
        out[36..40].copy_from_slice(&self.signature_proof_version.0.to_be_bytes());
        out[40..48].copy_from_slice(&self.start_height.to_be_bytes());
        out[48..56].copy_from_slice(&self.end_height.to_be_bytes());
        out[56..88].copy_from_slice(&self.parent_block_id.0);
        out[88..120].copy_from_slice(&self.last_block_id.0);
        out[120..152].copy_from_slice(&self.auth_list_commitment.0);
        out
    }

    pub fn decode(raw: &[u8]) -> Result<Self> {
        ensure!(
            raw.len() == SIGNATURE_PUBLIC_VALUES_BYTES,
            "incorrect signature journal length"
        );
        let value = Self {
            network_instance_id: B256::from_slice(&raw[0..32]),
            protocol_version: ProtocolVersion(u32::from_be_bytes(raw[32..36].try_into()?)),
            signature_proof_version: SignatureProofVersion(u32::from_be_bytes(
                raw[36..40].try_into()?,
            )),
            start_height: u64::from_be_bytes(raw[40..48].try_into()?),
            end_height: u64::from_be_bytes(raw[48..56].try_into()?),
            parent_block_id: B256::from_slice(&raw[56..88]),
            last_block_id: B256::from_slice(&raw[88..120]),
            auth_list_commitment: B256::from_slice(&raw[120..152]),
        };
        value.validate()?;
        Ok(value)
    }

    pub fn context_id(self) -> B256 {
        let mut hash = Keccak256::new();
        hash.update(keccak256(b"METIS_SIGNATURE_CONTEXT_V1"));
        hash.update(self.encode());
        hash.finalize()
    }

    fn validate(self) -> Result<()> {
        ensure!(
            self.network_instance_id != B256::ZERO
                && self.protocol_version.rules().is_ok()
                && self.signature_proof_version == SignatureProofVersion::V1
                && self.parent_block_id != B256::ZERO
                && self.last_block_id != B256::ZERO
                && self.auth_list_commitment != B256::ZERO
                && self.start_height != 0
                && self.end_height >= self.start_height,
            "invalid signature context"
        );
        Ok(())
    }
}

pub fn initial_auth_list_commitment(
    network: B256,
    protocol_version: ProtocolVersion,
    start: u64,
    end: u64,
    parent: B256,
) -> B256 {
    let mut hash = Keccak256::new();
    hash.update(keccak256(b"METIS_AUTH_LIST"));
    hash.update(network);
    hash.update(protocol_version.0.to_be_bytes());
    hash.update(start.to_be_bytes());
    hash.update(end.to_be_bytes());
    hash.update(parent);
    hash.finalize()
}

pub fn append_auth_height(prior: B256, height: u64, roots: &[[u8; 32]]) -> Result<B256> {
    ensure!(
        (1..=MAX_REPLAY_SIGNATURE_COUNT + usize::from(MAX_KEY_REVEALS_PER_CANDIDATE))
            .contains(&roots.len()),
        "invalid obligation count"
    );
    let mut hash = Keccak256::new();
    hash.update(prior);
    hash.update(height.to_be_bytes());
    hash.update([u8::try_from(roots.len())?]);
    hash.update(roots.as_flattened());
    Ok(hash.finalize())
}

/// A key of the Batch, with what verifying under it derives from its bytes.
struct Signer {
    key: SigningKey,
    id: [u8; 32],
    expanded: VerifyingKey<MlDsa65>,
}

/// The keys that have signed in this Batch: the validator signs every height,
/// and few sequencers win the Bids.
struct Signers {
    network: [u8; 32],
    policy: SignaturePolicy,
    known: Vec<Signer>,
}

impl Signers {
    /// Expands a new key only if it is the one named, and keeps it only if
    /// its signature is valid.
    fn verify(
        &mut self,
        key: &SigningKey,
        key_id: [u8; 32],
        digest: &[u8; 32],
        signature: &[u8],
    ) -> Result<()> {
        let known = self.known.iter().find(|signer| signer.key == *key);
        let id = known.map_or_else(|| key.id(self.network), |signer| signer.id);
        ensure!(id == key_id, "signature witness KeyID mismatch");
        let verify = |expanded: &_| {
            ensure!(
                verify_ml_dsa_65(expanded, digest, signature),
                "invalid native signature"
            );
            Ok(())
        };
        if let Some(signer) = known {
            return verify(&signer.expanded);
        }
        let expanded = self.policy.parse(key).context("invalid native signature")?;
        verify(&expanded)?;
        self.known.push(Signer {
            key: key.clone(),
            id,
            expanded,
        });
        Ok(())
    }
}

/// Checks signatures and exact journal contents for one complete range. The
/// caller supplies the signature proof version pinned by the
/// approved program. State authentication must independently match the journal
/// against the obligations derived from the historical parent roles.
pub struct SignatureBatchVerifier<'a> {
    schedule: crate::ReplaySchedule<'a>,
    expected: SignaturePublicValues,
    enrollment: SignaturePolicy,
    signers: Signers,
    parent_time: Option<u64>,
    height: u64,
    parent: B256,
    auth: B256,
}

impl<'a> SignatureBatchVerifier<'a> {
    pub fn new(
        expected: SignaturePublicValues,
        approved_signature_version: SignatureProofVersion,
        schedule: crate::ReplaySchedule<'a>,
    ) -> Result<Self> {
        expected.validate()?;
        ensure!(
            expected.signature_proof_version == approved_signature_version
                && expected.network_instance_id == schedule.network(),
            "unexpected signature proof version or network"
        );
        Ok(Self {
            schedule,
            enrollment: SignaturePolicy::enrollment(expected.protocol_version)?,
            signers: Signers {
                network: expected.network_instance_id.0,
                policy: SignaturePolicy::signing(expected.protocol_version)?,
                known: Vec::new(),
            },
            parent_time: None,
            height: expected.start_height - 1,
            parent: expected.parent_block_id,
            auth: initial_auth_list_commitment(
                expected.network_instance_id,
                expected.protocol_version,
                expected.start_height,
                expected.end_height,
                expected.parent_block_id,
            ),
            expected,
        })
    }

    /// Checks a height before advancing. The borrowed public keys and signatures
    /// must be provided in Bid, Result order. PoPs
    /// follow the candidate order up to the outcome committed by the record.
    pub fn push(
        &mut self,
        inputs: &ReplayInputs,
        keys: &[&SigningKey],
        signatures: &[&[u8]],
        reveals: &[KeyRevealSidecar],
    ) -> Result<()> {
        let height = self.height.checked_add(1).context("height overflow")?;
        ensure!(
            height <= self.expected.end_height
                && inputs.header.height == height
                && inputs.body.context.height == height
                && inputs.header.network_instance_id == self.expected.network_instance_id.0
                && inputs.body.context.network_instance_id == self.expected.network_instance_id.0
                && inputs.body.context.protocol_version == self.expected.protocol_version
                && inputs.header.parent_id == self.parent.0
                && inputs.body.context.parent.block_id == self.parent.0
                && self
                    .parent_time
                    .is_none_or(|time| time == inputs.body.context.parent.time),
            "record outside signature context"
        );
        inputs.verify_scheduled_time(self.schedule)?;
        inputs.verify_body_commitments()?;
        let statements = inputs.auth_statements()?;
        ensure!(
            statements.len() == keys.len() && statements.len() == signatures.len(),
            "incomplete signature witness"
        );
        for ((statement, key), signature) in statements.iter().zip(keys).zip(signatures) {
            self.signers
                .verify(key, statement.key_id, &statement.digest, signature)?;
        }
        let pops = inputs.key_reveal_auth_inputs()?;
        ensure!(pops.len() == reveals.len(), "incomplete key reveal witness");
        let mut roots: Vec<_> = statements.iter().map(|s| s.tree_hash_root().0).collect();
        for (statement, witness) in pops.iter().zip(reveals) {
            statement.verify(&self.enrollment, witness)?;
            roots.push(statement.tree_hash_root().0);
        }
        self.auth = append_auth_height(self.auth, height, &roots)?;
        self.parent = derive_block_id(HeaderRoot(Hash(inputs.header.tree_hash_root().0)))
            .0
            .0
            .into();
        self.height = height;
        self.parent_time = Some(inputs.header.time);
        Ok(())
    }

    pub fn finish(self) -> Result<SignaturePublicValues> {
        ensure!(
            self.height == self.expected.end_height
                && self.parent == self.expected.last_block_id
                && self.auth == self.expected.auth_list_commitment,
            "signature range endpoint or commitment mismatch"
        );
        Ok(self.expected)
    }
}

/// The recursive Guest verifies each child proof and its program/VK before
/// passing its decoded journal to this relation. The supplied roots are
/// untrusted and are authenticated against that child's commitment.
pub struct SignatureAggregation {
    expected: SignaturePublicValues,
    height: u64,
    parent: B256,
    auth: B256,
}

impl SignatureAggregation {
    pub fn new(expected: SignaturePublicValues) -> Result<Self> {
        expected.validate()?;
        Ok(Self {
            expected,
            height: expected.start_height - 1,
            parent: expected.parent_block_id,
            auth: initial_auth_list_commitment(
                expected.network_instance_id,
                expected.protocol_version,
                expected.start_height,
                expected.end_height,
                expected.parent_block_id,
            ),
        })
    }

    pub fn push_child(
        &mut self,
        child: SignaturePublicValues,
        roots_by_height: &[Vec<[u8; 32]>],
    ) -> Result<()> {
        child.validate()?;
        ensure!(
            child.network_instance_id == self.expected.network_instance_id
                && child.protocol_version == self.expected.protocol_version
                && child.signature_proof_version == self.expected.signature_proof_version
                && self.height.checked_add(1) == Some(child.start_height)
                && child.end_height <= self.expected.end_height
                && child.parent_block_id == self.parent,
            "discontinuous signature proof context"
        );
        ensure!(
            u64::try_from(roots_by_height.len())? == child.end_height - child.start_height + 1,
            "incomplete child obligation roots"
        );
        let mut child_auth = initial_auth_list_commitment(
            child.network_instance_id,
            child.protocol_version,
            child.start_height,
            child.end_height,
            child.parent_block_id,
        );
        let mut auth = self.auth;
        for (height, roots) in (child.start_height..=child.end_height).zip(roots_by_height) {
            child_auth = append_auth_height(child_auth, height, roots)?;
            auth = append_auth_height(auth, height, roots)?;
        }
        ensure!(
            child_auth == child.auth_list_commitment,
            "child obligation commitment mismatch"
        );
        self.auth = auth;
        self.height = child.end_height;
        self.parent = child.last_block_id;
        Ok(())
    }

    pub fn finish(self) -> Result<SignaturePublicValues> {
        ensure!(
            self.height == self.expected.end_height
                && self.parent == self.expected.last_block_id
                && self.auth == self.expected.auth_list_commitment,
            "signature aggregation endpoint or commitment mismatch"
        );
        Ok(self.expected)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use ml_dsa::{Keypair as _, signature::Signer as _};

    #[test]
    fn only_a_named_key_with_a_valid_signature_is_kept() {
        let network = [7; 32];
        let digest = [9; 32];
        let signer = |seed: u8| {
            let secret = ml_dsa::SigningKey::<MlDsa65>::from_seed(&[seed; 32].into());
            let key = SigningKey {
                algorithm: crate::ML_DSA_65_ALGORITHM,
                public_key: secret.verifying_key().encode().to_vec().try_into().unwrap(),
            };
            (key, secret.sign(&digest).encode().to_vec())
        };
        let (key, signature) = signer(1);
        let (other, other_signature) = signer(2);
        let id = key.id(network);
        let mut signers = Signers {
            network,
            policy: SignaturePolicy::signing(ProtocolVersion(1)).unwrap(),
            known: Vec::new(),
        };

        // Another key, even with its own valid signature.
        let err = signers.verify(&other, id, &digest, &other_signature);
        assert_eq!(
            err.unwrap_err().to_string(),
            "signature witness KeyID mismatch"
        );
        assert!(signers.known.is_empty());
        let err = signers.verify(&key, id, &digest, &other_signature);
        assert_eq!(err.unwrap_err().to_string(), "invalid native signature");
        assert!(signers.known.is_empty());

        // Kept once, and still checked every time.
        for _ in 0..2 {
            signers.verify(&key, id, &digest, &signature).unwrap();
            assert_eq!(signers.known.len(), 1);
        }
        assert!(
            signers
                .verify(&key, other.id(network), &digest, &signature)
                .is_err()
        );
        assert!(signers.verify(&key, id, &[8; 32], &signature).is_err());
        assert_eq!(signers.known.len(), 1);
    }
}
