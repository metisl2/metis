//! Public journal and native relation for the external Signature Guest.
use crate::{
    Hash, HeaderRoot, ProtocolVersion, SignaturePolicy, SignatureProofVersion, SigningKey,
    derive_block_id,
    key_reveal::{KeyRevealSidecar, MAX_KEY_REVEALS_PER_CANDIDATE},
    normal::{MAX_REPLAY_SIGNATURE_COUNT, ReplayInputs},
    signature::ParsedKey,
};
use alloy_primitives::{B256, Keccak256, keccak256};
use anyhow::{Context, Result, ensure};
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

/// A key that signed an earlier obligation of the Batch, with what verifying
/// under it derives from its bytes alone.
struct Signer {
    algorithm: u16,
    public_key: Vec<u8>,
    id: [u8; 32],
    key: ParsedKey,
}

/// Checks signatures and exact journal contents for one complete range. The
/// caller supplies the signature proof version pinned by the
/// approved program. State authentication must independently match the journal
/// against the obligations derived from the historical parent roles.
pub struct SignatureBatchVerifier<'a> {
    schedule: crate::ReplaySchedule<'a>,
    expected: SignaturePublicValues,
    policy: SignaturePolicy,
    enrollment: SignaturePolicy,
    /// The validator signs every height, and few sequencers win the Bids.
    signers: Vec<Signer>,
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
            policy: SignaturePolicy::signing(expected.protocol_version)?,
            enrollment: SignaturePolicy::enrollment(expected.protocol_version)?,
            signers: Vec::new(),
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
            let known = self.signers.iter().position(|signer| {
                signer.algorithm == key.algorithm && signer.public_key[..] == key.public_key[..]
            });
            let id = match known {
                Some(i) => self.signers[i].id,
                None => key.id(self.expected.network_instance_id.0),
            };
            ensure!(id == statement.key_id, "signature witness KeyID mismatch");
            let signer = match known {
                Some(i) => &self.signers[i],
                None => {
                    self.signers.push(Signer {
                        algorithm: key.algorithm,
                        public_key: key.public_key.to_vec(),
                        id,
                        key: self.policy.parse(key).context("invalid native signature")?,
                    });
                    &self.signers[self.signers.len() - 1]
                }
            };
            ensure!(
                signer.key.verify(&statement.digest, signature),
                "invalid native signature"
            );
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
