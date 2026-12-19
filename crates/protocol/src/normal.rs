//! Canonical replay containers for the native consensus protocol.
use crate::{key_reveal::KeyRevealFaultLocator, payload::ObjectDescriptor};
use ssz_derive::{Decode, Encode};
use ssz_types::{
    VariableList,
    typenum::{U2, U16, U65536, U1048576, U8388608},
};
use tree_hash_derive::TreeHash;

type Root = [u8; 32];
const NOTICE_LEAD_SECONDS: u64 = 1;
const BID_SIGNING: u8 = 2;
const BLOCK_SIGNING: u8 = 4;
pub const INVALID_CANDIDATE_SSZ: u8 = 1;
pub const INVALID_EXECUTION_HASH: u8 = 2;
pub const INVALID_KEY_REVEAL: u8 = 3;
pub const INVALID_TRANSACTION_COUNT: u8 = 4;
pub const INVALID_EXECUTION_BLOCK_SIZE: u8 = 5;
pub const MIN_CANDIDATE_BYTES: u64 = 1 << 20;
pub const MAX_CANDIDATE_BYTES: u64 = 8 << 20;

pub use crate::signature::Signature;
pub(crate) const BASE_REPLAY_SIGNATURE_COUNT: usize = 2;
pub const MAX_RECORD_BYTES: usize = 12 << 20;
pub type TransactionBytes = VariableList<u8, U1048576>;
pub type CandidateBytes = VariableList<u8, U8388608>;

#[derive(
    Clone,
    Debug,
    PartialEq,
    Eq,
    Decode,
    Encode,
    TreeHash,
    alloy_rlp::RlpEncodable,
    alloy_rlp::RlpDecodable,
)]
pub struct Head {
    pub h: u64,
    pub e: u64,
    pub time: u64,
    pub block_id: Root,
    pub consensus_root: Root,
    pub execution_hash: Root,
    pub execution_root: Root,
}

/// Raw RLP sections of the Go archive Witness.
#[derive(Clone, Copy, Debug)]
pub struct WitnessSections<'a> {
    pub head: &'a [u8],
    pub native_table: &'a [u8],
    pub native_frontier: &'a [u8],
    pub execution: &'a [u8],
}

impl<'a> WitnessSections<'a> {
    pub fn decode(mut raw: &'a [u8]) -> anyhow::Result<Self> {
        use alloy_rlp::Header;
        let mut payload = Header::decode_bytes(&mut raw, true)?;
        anyhow::ensure!(raw.is_empty(), "trailing Witness data");
        let mut sections = [&[][..]; 4];
        for section in &mut sections {
            anyhow::ensure!(!payload.is_empty(), "expected four Witness sections");
            let item = payload;
            let header = Header::decode(&mut payload)?;
            payload = &payload[header.payload_length..];
            *section = &item[..item.len() - payload.len()];
        }
        anyhow::ensure!(payload.is_empty(), "expected four Witness sections");
        let [head, native_table, native_frontier, execution] = sections;
        Ok(Self {
            head,
            native_table,
            native_frontier,
            execution,
        })
    }
}
#[derive(Clone, Debug, Decode, Encode, TreeHash)]
pub struct Open {
    pub validator_key_id: Root,
    pub network_instance_id: Root,
    pub protocol_version: crate::ProtocolVersion,
    pub parent: Head,
    pub height: u64,
    pub attempt: u64,
    pub open_time: u64,
    pub execution_time: u64,
    pub bid_deadline: u64,
    pub selection_deadline: u64,
    pub reveal_window: u64,
    pub pacing: u64,
    pub publication_plan: Root,
    pub max_candidate_bytes: u64,
}
#[derive(Debug, Decode, Encode, TreeHash)]
pub struct Input {
    pub bid_gwei: u64,
    pub transactions: VariableList<TransactionBytes, U65536>,
    pub key_reveals: VariableList<crate::key_reveal::KeyRevealCommitment, U16>,
}

impl Input {
    pub fn key_reveal_request_bytes(&self) -> Vec<u8> {
        use ssz::Encode;
        self.key_reveals.as_ssz_bytes()
    }
}
#[derive(Clone, Debug, Decode, Encode, TreeHash)]
pub struct Bid {
    pub sequencer_key_id: Root,
    pub auction_id: Root,
    pub sequencer_index: u64,
    pub amount: u64,
    pub payload: Root,
    pub execution_hash: Root,
}
#[derive(Clone, Debug, Decode, Encode, TreeHash)]
pub struct Selection {
    pub auction_id: Root,
    pub winning_bid: Root,
    pub signed_time: u64,
    pub reveal_deadline: u64,
}
#[derive(Clone, Debug, Encode, TreeHash)]
pub struct ResultBody {
    pub open_root: Root,
    pub selection_root: Root,
    pub payload: Root,
    pub execution_hash: Root,
    pub predicate: u8,
    pub decision_window_start: u64,
    pub evidence: DecisionEvidence,
}
#[derive(Clone, Debug, Decode, Encode, TreeHash)]
pub struct Header {
    pub network_instance_id: Root,
    pub kind: u8,
    pub height: u64,
    pub time: u64,
    pub execution_time: u64,
    pub parent_id: Root,
    pub consensus_root: Root,
    pub execution_hash: Root,
    pub body_root: Root,
}
#[derive(Debug, Decode, Encode, TreeHash)]
pub struct SignedBid {
    pub bid: Bid,
    pub signature: Signature,
    pub descriptor: ObjectDescriptor,
}
#[derive(Debug, Decode, Encode)]
pub struct ReplayRecord {
    pub open: Open,
    pub winner: SignedBid,
    pub selection: Selection,
    pub original_input: CandidateBytes,
    pub body: ResultBody,
    pub header: Header,
    pub signature: Signature,
    pub key_reveal_witnesses: VariableList<crate::key_reveal::KeyRevealSidecar, U16>,
    pub signer_keys: VariableList<crate::SigningKey, U2>,
}

#[derive(Debug, Decode, Encode)]
pub struct SignatureSidecar {
    pub record_hash: Root,
    pub signatures: VariableList<Signature, U2>,
    pub key_reveal_witnesses: VariableList<crate::key_reveal::KeyRevealSidecar, U16>,
}

#[derive(Clone, Debug, Decode, Encode)]
#[ssz(enum_behaviour = "union")]
pub enum DecisionEvidence {
    None([u8; 0]),
    Fault(KeyRevealFaultLocator),
}

impl tree_hash::TreeHash for DecisionEvidence {
    fn tree_hash_type() -> tree_hash::TreeHashType {
        tree_hash::TreeHashType::Container
    }

    fn tree_hash_packed_encoding(&self) -> tree_hash::PackedEncoding {
        unreachable!("decision evidence is not packed")
    }

    fn tree_hash_packing_factor() -> usize {
        unreachable!("decision evidence is not packed")
    }

    fn tree_hash_root(&self) -> tree_hash::Hash256 {
        let (selector, root) = match self {
            Self::None(_) => (0, tree_hash::Hash256::ZERO),
            Self::Fault(fault) => (1, fault.tree_hash_root()),
        };
        tree_hash::mix_in_selector(&root, selector).expect("valid decision evidence selector")
    }
}

impl ssz::Decode for ResultBody {
    fn is_ssz_fixed_len() -> bool {
        false
    }

    fn from_ssz_bytes(bytes: &[u8]) -> Result<Self, ssz::DecodeError> {
        let mut builder = ssz::SszDecoderBuilder::new(bytes);
        for _ in 0..4 {
            builder.register_type::<Root>()?;
        }
        builder.register_type::<u8>()?;
        builder.register_type::<u64>()?;
        builder.register_type::<DecisionEvidence>()?;
        let mut decoder = builder.build()?;
        let body = Self {
            open_root: decoder.decode_next()?,
            selection_root: decoder.decode_next()?,
            payload: decoder.decode_next()?,
            execution_hash: decoder.decode_next()?,
            predicate: decoder.decode_next()?,
            decision_window_start: decoder.decode_next()?,
            evidence: decoder.decode_next()?,
        };
        body.key_reveal_fault()
            .map_err(|err| ssz::DecodeError::BytesInvalid(err.to_string()))?;
        Ok(body)
    }
}

impl ResultBody {
    pub fn root(&self) -> Root {
        use tree_hash::TreeHash;
        self.tree_hash_root().0
    }

    pub fn key_reveal_fault(&self) -> anyhow::Result<Option<&KeyRevealFaultLocator>> {
        let fault = match &self.evidence {
            DecisionEvidence::None(_) => None,
            DecisionEvidence::Fault(fault) => Some(fault),
        };
        anyhow::ensure!(
            (self.predicate == INVALID_KEY_REVEAL) == fault.is_some()
                && fault.is_none_or(KeyRevealFaultLocator::valid),
            "invalid key reveal fault locator"
        );
        Ok(fault)
    }
}

#[derive(Debug, Decode, Encode)]
pub struct ReplayBid {
    pub bid: Bid,
    descriptor: ObjectDescriptor,
}

#[derive(Debug, Decode, Encode)]
pub struct ReplayInputs {
    pub open: Open,
    pub winner: ReplayBid,
    selection: Selection,
    pub original_input: CandidateBytes,
    pub body: ResultBody,
    pub header: Header,
}

pub struct ReplayIdentity<'a> {
    pub schedule: crate::ReplaySchedule<'a>,
    pub parent_execution_time: u64,
}

#[derive(TreeHash)]
pub(crate) struct AuthStatement {
    instance: Root,
    height: u64,
    parent_id: Root,
    parent_root: Root,
    attempt: u64,
    purpose: u8,
    entity: u64,
    pub(crate) key_id: Root,
    object_id: Root,
    pub(crate) digest: Root,
}

#[derive(TreeHash)]
pub(crate) struct KeyRevealAuthStatement {
    pub(crate) context: AuthStatement,
    request_id: Root,
    algorithm: u16,
    pop_commitment: Root,
    outcome: u8,
}

impl KeyRevealAuthStatement {
    pub(crate) fn verify(
        &self,
        policy: &crate::SignaturePolicy,
        witness: &crate::key_reveal::KeyRevealSidecar,
    ) -> anyhow::Result<()> {
        use crate::key_reveal::KeyRevealCommitment;
        let reveal = KeyRevealCommitment {
            sequence: self.context.entity,
            algorithm: self.algorithm,
            key_id: self.context.key_id,
            pop_commitment: self.pop_commitment,
        };
        let outcome = policy.verify_key_reveal_witness(
            self.context.instance,
            &reveal,
            &self.context.digest,
            Some(witness),
        )?;
        anyhow::ensure!(
            outcome as u8 == self.outcome,
            "key reveal authentication outcome mismatch"
        );
        Ok(())
    }
}

/// Derive the execution timestamp from the authenticated last EL header.
/// Intervening CL-only results never advance this cursor.
pub fn execution_time(parent_el_time: u64, open_time: u64) -> anyhow::Result<u64> {
    let next = parent_el_time
        .checked_add(1)
        .ok_or_else(|| anyhow::anyhow!("execution timestamp overflow"))?;
    Ok(next.max(open_time))
}

impl ReplayInputs {
    /// The smallest replay has empty OriginalInput and no fault locator.
    /// Include the two variable offsets and the None selector in ResultBody.
    pub fn minimum_ssz_bytes() -> usize {
        use ssz::Encode;
        let body = ResultBody {
            open_root: [0; 32],
            selection_root: [0; 32],
            payload: [0; 32],
            execution_hash: [0; 32],
            predicate: 0,
            decision_window_start: 0,
            evidence: DecisionEvidence::None([]),
        };
        Open::ssz_fixed_len()
            + ReplayBid::ssz_fixed_len()
            + Selection::ssz_fixed_len()
            + CandidateBytes::ssz_fixed_len()
            + ResultBody::ssz_fixed_len()
            + Header::ssz_fixed_len()
            + body.ssz_bytes_len()
    }

    /// Standalone native verification uses the registered client release.
    pub fn verify_execution_time(&self) -> anyhow::Result<()> {
        self.verify_scheduled_time(crate::ReplaySchedule::client(
            self.open.network_instance_id.into(),
        ))
    }

    /// State replay also authenticates the parent's execution timestamp.
    pub fn verify_scheduled_time(&self, schedule: crate::ReplaySchedule<'_>) -> anyhow::Result<()> {
        let o = &self.open;
        let h = &self.header;
        let rules = schedule.open_rules(o.execution_time)?;
        // Even a zero-time Genesis requires T_exec >= parentEL.timestamp + 1.
        anyhow::ensure!(
            o.network_instance_id == schedule.network().0
                && o.execution_time > 0
                && o.protocol_version == rules.protocol_version
                && h.execution_time == o.execution_time
                && h.time >= h.execution_time
                && o.open_time >= o.parent.time
                && h.time > o.parent.time
                && o.open_time <= o.execution_time
                && o.open_time
                    .checked_add(1)
                    .is_some_and(|max| o.execution_time <= max),
            "invalid execution time or protocol version"
        );
        Ok(())
    }

    pub fn verify_body_commitments(&self) -> anyhow::Result<()> {
        use anyhow::ensure;
        use tree_hash::TreeHash;
        self.body.key_reveal_fault()?;
        ensure!(
            self.open.tree_hash_root().0 == self.body.open_root
                && self.selection.id() == self.body.selection_root
                && self.body.root() == self.header.body_root,
            "record differs from committed Open, Selection or body"
        );
        Ok(())
    }

    /// Attach the detached signer and PoP witnesses for signed archive verification.
    pub fn with_witnesses(
        self,
        signatures: &[Signature],
        signer_keys: VariableList<crate::SigningKey, U2>,
        key_reveal_witnesses: VariableList<crate::key_reveal::KeyRevealSidecar, U16>,
    ) -> anyhow::Result<ReplayRecord> {
        use anyhow::ensure;
        ensure!(
            signatures.len() == BASE_REPLAY_SIGNATURE_COUNT
                && signer_keys.len() == BASE_REPLAY_SIGNATURE_COUNT,
            "incomplete native signature witness"
        );
        self.body.key_reveal_fault()?;
        use ssz::Encode as _;
        let record = ReplayRecord {
            open: self.open,
            winner: SignedBid {
                bid: self.winner.bid,
                descriptor: self.winner.descriptor,
                signature: signatures[0].clone(),
            },
            selection: self.selection,
            original_input: self.original_input,
            body: self.body,
            header: self.header,
            signature: signatures[1].clone(),
            key_reveal_witnesses,
            signer_keys,
        };
        ensure!(
            record.ssz_bytes_len() <= MAX_RECORD_BYTES,
            "oversized reconstructed record"
        );
        Ok(record)
    }

    pub fn auth_roots(&self) -> anyhow::Result<Vec<Root>> {
        use tree_hash::TreeHash;
        let mut roots: Vec<_> = self
            .auth_statements()?
            .iter()
            .map(|statement| statement.tree_hash_root().0)
            .collect();
        roots.extend(
            self.key_reveal_auth_inputs()?
                .into_iter()
                .map(|statement| statement.tree_hash_root().0),
        );
        Ok(roots)
    }

    /// Detached witnesses use the exact checked prefix, including a possible
    /// terminal negative cryptographic obligation.
    pub fn key_reveal_witness_count(&self) -> anyhow::Result<usize> {
        Ok(self.key_reveal_auth_inputs()?.len())
    }

    /// Required DA openings for this NORMAL candidate, including keys whose
    /// authenticated requests are rejected by business rules.
    pub fn normal_reveal_keys(&self) -> anyhow::Result<impl Iterator<Item = (u16, Root)>> {
        anyhow::ensure!(self.header.kind == 1, "expected NORMAL replay record");
        Ok(self
            .key_reveal_auth_inputs()?
            .into_iter()
            .map(|statement| (statement.algorithm, statement.context.key_id)))
    }

    pub(crate) fn key_reveal_auth_inputs(&self) -> anyhow::Result<Vec<KeyRevealAuthStatement>> {
        use crate::key_reveal::{KeyRevealFaultStage, KeyRevealOutcome};
        use anyhow::{anyhow, ensure};
        use ssz::{Decode, Encode};

        match (self.header.kind, self.body.predicate) {
            (2, 0) if self.original_input.is_empty() => return Ok(Vec::new()),
            (3, INVALID_CANDIDATE_SSZ) => return Ok(Vec::new()),
            (1, 0)
            | (3, INVALID_TRANSACTION_COUNT)
            | (3, INVALID_EXECUTION_HASH | INVALID_EXECUTION_BLOCK_SIZE | INVALID_KEY_REVEAL) => {}
            _ => {
                return Err(anyhow!(
                    "result differs from key reveal authentication schema"
                ));
            }
        }
        let input = Input::from_ssz_bytes(&self.original_input)
            .map_err(|_| anyhow!("invalid key reveal authentication candidate"))?;
        ensure!(
            input.as_ssz_bytes().as_slice() == &self.original_input[..],
            "noncanonical key reveal authentication candidate"
        );
        if self.body.predicate == INVALID_TRANSACTION_COUNT {
            self.body.key_reveal_fault()?;
            return Ok(Vec::new());
        }
        let mut count = input.key_reveals.len();
        let mut fault_outcome = KeyRevealOutcome::Valid;
        if let Some(fault) = self.body.key_reveal_fault()? {
            let index = usize::from(fault.index);
            ensure!(index < count, "invalid key reveal fault locator");
            count = index;
            if fault.stage == KeyRevealFaultStage::PublicKey as u8 {
                fault_outcome = KeyRevealOutcome::InvalidPublicKey;
                count += 1;
            } else if fault.stage == KeyRevealFaultStage::PoP as u8 {
                fault_outcome = KeyRevealOutcome::InvalidPoP;
                count += 1;
            }
        }
        if count == 0 {
            return Ok(Vec::new());
        }
        let bid = &self.winner.bid;
        let descriptor = ObjectDescriptor::new(1, 1, &self.original_input);
        ensure!(
            self.winner.descriptor == descriptor
                && bid.payload
                    == crate::payload::payload_commitment(
                        crate::Hash(bid.auction_id),
                        descriptor,
                        &[]
                    )
                    .0
                && bid.payload == self.body.payload,
            "unattributable key reveal authentication candidate"
        );
        let open = &self.open;
        let hub = crate::addresses::L2_REQUEST_HUB.into_array();
        Ok(input.key_reveals[..count]
            .iter()
            .enumerate()
            .map(|(i, entry)| {
                let outcome = if i + 1 == count {
                    fault_outcome
                } else {
                    KeyRevealOutcome::Valid
                };
                let context = AuthStatement {
                    instance: open.network_instance_id,
                    height: open.height,
                    parent_id: open.parent.block_id,
                    parent_root: open.parent.consensus_root,
                    attempt: open.attempt,
                    purpose: crate::key_reveal::KEY_REVEAL_POP_SIGNING,
                    entity: entry.sequence,
                    key_id: entry.key_id,
                    object_id: bid.payload,
                    digest: crate::hub::request_pop_digest(
                        open.network_instance_id,
                        hub,
                        entry.sequence,
                        entry.key_id,
                    ),
                };
                KeyRevealAuthStatement {
                    context,
                    request_id: crate::hub::request_id(
                        open.network_instance_id,
                        hub,
                        entry.sequence,
                    ),
                    algorithm: entry.algorithm,
                    pop_commitment: entry.pop_commitment,
                    outcome: outcome as u8,
                }
            })
            .collect())
    }

    pub(crate) fn auth_statements(&self) -> anyhow::Result<Vec<AuthStatement>> {
        use crate::{Hash, HeaderRoot, derive_block_id};
        use tree_hash::TreeHash;
        let o = &self.open;
        let mut statements = Vec::with_capacity(BASE_REPLAY_SIGNATURE_COUNT);
        let mut add = |purpose, tag: &[u8], entity, key_id, object_id, root| {
            let digest = crate::identity::hash_root_with_domain(
                Hash(root),
                Hash(crate::payload::domain(tag)),
            )
            .0;
            statements.push(AuthStatement {
                instance: o.network_instance_id,
                height: o.height,
                parent_id: o.parent.block_id,
                parent_root: o.parent.consensus_root,
                attempt: o.attempt,
                purpose,
                entity,
                key_id,
                object_id,
                digest,
            })
        };
        let key = o.validator_key_id;
        let bid = &self.winner.bid;
        add(
            BID_SIGNING,
            b"METIS_BID_SIGN",
            bid.sequencer_index,
            bid.sequencer_key_id,
            bid.id(),
            bid.tree_hash_root().0,
        );
        let header = self.header.tree_hash_root().0;
        add(
            BLOCK_SIGNING,
            b"METIS_BLOCK_SIGN",
            0,
            key,
            derive_block_id(HeaderRoot(Hash(header))).0.0,
            header,
        );
        Ok(statements)
    }
}

fn auction_id_for(domain: &[u8], root: Root) -> Root {
    crate::keccak256(&[crate::payload::domain(domain), root].concat()).0
}
impl Selection {
    pub fn id(&self) -> Root {
        use tree_hash::TreeHash;
        auction_id_for(b"METIS_SELECTION_ID", self.tree_hash_root().0)
    }
}
impl Bid {
    pub fn id(&self) -> Root {
        use tree_hash::TreeHash;
        auction_id_for(b"METIS_BID_ID", self.tree_hash_root().0)
    }
}
impl ReplayRecord {
    /// Decode an original signed record under the common replay byte limit.
    pub fn decode_canonical(raw: &[u8]) -> anyhow::Result<Self> {
        use anyhow::{anyhow, ensure};
        use ssz::{Decode as _, Encode as _};

        ensure!(raw.len() <= MAX_RECORD_BYTES, "oversized record");
        let record =
            Self::from_ssz_bytes(raw).map_err(|err| anyhow!("invalid record SSZ: {err:?}"))?;
        ensure!(record.as_ssz_bytes() == raw, "noncanonical record");
        Ok(record)
    }

    pub fn replay_inputs(&self) -> ReplayInputs {
        ReplayInputs {
            open: self.open.clone(),
            winner: ReplayBid {
                bid: self.winner.bid.clone(),
                descriptor: self.winner.descriptor,
            },
            selection: self.selection.clone(),
            original_input: self.original_input.clone(),
            body: self.body.clone(),
            header: self.header.clone(),
        }
    }

    pub fn head(&self, e: u64, execution_root: Root) -> Head {
        self.header.head(e, execution_root)
    }

    pub fn signatures(&self) -> Vec<&[u8]> {
        vec![&self.winner.signature, &self.signature]
    }

    /// Authenticate the signed result and the original input it commits.
    pub fn authenticate_result<'a>(
        &self,
        parent: &Head,
        instance: Root,
        parent_execution_time: u64,
        validator: &crate::KeyRecord,
        bidder: impl Fn(&Bid) -> anyhow::Result<&'a crate::KeyRecord>,
    ) -> anyhow::Result<()> {
        self.replay_inputs().authenticate_signed(
            parent,
            ReplayIdentity {
                schedule: crate::ReplaySchedule::client(instance.into()),
                parent_execution_time,
            },
            validator,
            bidder,
            &self.signatures(),
            &self.signer_keys,
        )
    }
}

impl Header {
    pub fn head(&self, e: u64, execution_root: Root) -> Head {
        use crate::{Hash, HeaderRoot, derive_block_id};
        use tree_hash::TreeHash;
        let h = self;
        Head {
            h: h.height,
            e,
            time: h.time,
            block_id: derive_block_id(HeaderRoot(Hash(h.tree_hash_root().0))).0.0,
            consensus_root: h.consensus_root,
            execution_hash: h.execution_hash,
            execution_root,
        }
    }
}

impl ReplayInputs {
    /// Check the native signatures in Bid and Result order
    /// using the keys derived independently from the historical parent.
    pub fn authenticate_signed<'a>(
        &self,
        parent: &Head,
        identity: ReplayIdentity<'_>,
        validator: &crate::KeyRecord,
        bidder: impl Fn(&Bid) -> anyhow::Result<&'a crate::KeyRecord>,
        signatures: &[&[u8]],
        signer_keys: &[crate::SigningKey],
    ) -> anyhow::Result<()> {
        use anyhow::ensure;
        let key = self.authenticate_roles(parent, identity, validator, bidder)?;
        let policy = crate::SignaturePolicy::signing(self.open.protocol_version)?;
        let statements = self.auth_statements()?;
        ensure!(
            signatures.len() == statements.len() && signer_keys.len() == 2,
            "incomplete raw signatures"
        );
        for (statement, signature) in statements.iter().zip(signatures) {
            let (record, signer) = match statement.purpose {
                BID_SIGNING if statement.entity == self.winner.bid.sequencer_index => {
                    (key, &signer_keys[0])
                }
                BLOCK_SIGNING if statement.entity == 0 => (validator, &signer_keys[1]),
                _ => anyhow::bail!("invalid signer purpose or identity"),
            };
            ensure!(
                record.algorithm == signer.algorithm
                    && record.key_id == signer.id(self.open.network_instance_id),
                "public key differs from authenticated role"
            );
            ensure!(
                policy.verify(signer, &statement.digest, signature),
                "invalid native signature"
            );
        }
        Ok(())
    }

    /// Check structure and historical role bindings before deriving State obligations.
    /// The caller supplies the authenticated common parent, actual parent EL timestamp and native roles.
    pub fn authenticate_roles<'a>(
        &self,
        parent: &Head,
        ReplayIdentity {
            schedule,
            parent_execution_time,
        }: ReplayIdentity<'_>,
        validator: &crate::KeyRecord,
        bidder: impl Fn(&Bid) -> anyhow::Result<&'a crate::KeyRecord>,
    ) -> anyhow::Result<&'a crate::KeyRecord> {
        use anyhow::{Context, ensure};
        use tree_hash::TreeHash;
        let h = &self.header;
        let height = parent
            .h
            .checked_add(1)
            .context("consensus height overflow")?;
        ensure!(
            &self.open.parent == parent && h.parent_id == parent.block_id,
            "signed parent mismatch"
        );
        ensure!(
            h.height == height && self.open.height == height && h.time > parent.time,
            "signed height or time mismatch"
        );
        let instance = schedule.network().0;
        ensure!(
            h.network_instance_id == instance && self.open.network_instance_id == instance,
            "signed instance mismatch"
        );
        let o = &self.open;
        self.verify_scheduled_time(schedule)?;
        ensure!(
            execution_time(parent_execution_time, o.open_time)? == o.execution_time,
            "invalid frozen execution time"
        );
        let policy = crate::SignaturePolicy::signing(o.protocol_version)?;
        ensure!(
            validator.key_id == o.validator_key_id && policy.allows(validator.algorithm),
            "validator KeyID differs from parent binding"
        );
        ensure!(
            o.attempt > 0
                && o.open_time >= parent.time
                && o.open_time.checked_add(8).is_some()
                && o.open_time.checked_add(2) == Some(o.bid_deadline)
                && o.bid_deadline.checked_add(1) == Some(o.selection_deadline)
                && o.reveal_window == 2
                && o.pacing == 1
                && (MIN_CANDIDATE_BYTES..=MAX_CANDIDATE_BYTES).contains(&o.max_candidate_bytes),
            "invalid frozen Open context"
        );
        let body = &self.body;
        ensure!(
            h.body_root == body.root() && h.execution_hash == body.execution_hash,
            "signed body mismatch"
        );
        match h.kind {
            1 => ensure!(
                parent.e.checked_add(1).is_some()
                    && body.predicate == 0
                    && self.winner.bid.execution_hash == h.execution_hash,
                "invalid NORMAL execution anchor"
            ),
            2 | 3 => ensure!(
                h.execution_hash == parent.execution_hash,
                "CL-only execution anchor changed"
            ),
            _ => anyhow::bail!("unsupported result kind"),
        }
        let build_domain = crate::payload::domain(b"METIS_BUILD_CONTEXT");
        let build =
            crate::keccak256(&[&build_domain[..], &ssz::Encode::as_ssz_bytes(&self.open)].concat());
        let auction_domain = crate::payload::domain(b"METIS_AUCTION_ID");
        let auction = crate::keccak256(
            &[
                &auction_domain[..],
                &instance,
                &height.to_le_bytes(),
                &parent.block_id,
                &self.open.attempt.to_le_bytes(),
                &build.0,
            ]
            .concat(),
        );
        ensure!(
            self.winner.bid.auction_id == auction.0
                && self.selection.auction_id == auction.0
                && self.winner.bid.payload == body.payload
                && body.payload
                    == crate::payload::payload_commitment(auction, self.winner.descriptor, &[]).0,
            "signed payload mismatch"
        );
        let open_root = self.open.tree_hash_root().0;
        ensure!(
            body.open_root == open_root,
            "signed Open commitment mismatch"
        );
        let bid = &self.winner.bid;
        let descriptor = self.winner.descriptor;
        ensure!(
            descriptor.object_type == 1
                && descriptor.codec_version == 1
                && (1..=self.open.max_candidate_bytes).contains(&descriptor.original_length),
            "invalid bid descriptor"
        );
        let key = bidder(bid)?;
        ensure!(
            key.key_id == bid.sequencer_key_id && policy.allows(key.algorithm),
            "bid KeyID differs from parent binding"
        );
        let selection_id = self.selection.id();
        ensure!(
            body.selection_root == selection_id && self.selection.winning_bid == bid.id(),
            "signed selection mismatch"
        );
        ensure!(
            (self.open.bid_deadline..=self.open.selection_deadline)
                .contains(&self.selection.signed_time),
            "invalid selection window"
        );
        let start = body.decision_window_start;
        let end = decision_deadline(
            self.selection.signed_time,
            self.selection.reveal_deadline,
            self.open.reveal_window,
            start,
        )?;
        ensure!(
            h.time >= start && (h.kind != 2 || h.time >= end),
            "result before authorized window"
        );
        if h.kind == 2 {
            ensure!(
                self.original_input.is_empty() && body.predicate == 0,
                "invalid NO_REVEAL input"
            );
        } else {
            use ssz::{Decode, Encode};
            ensure!(
                !self.original_input.is_empty()
                    && self.winner.descriptor == ObjectDescriptor::new(1, 1, &self.original_input),
                "unattributable reveal bytes"
            );
            let canonical = Input::from_ssz_bytes(&self.original_input)
                .is_ok_and(|input| input.as_ssz_bytes().as_slice() == &self.original_input[..]);
            ensure!(
                matches!(
                    (h.kind, body.predicate, canonical),
                    (1, 0, true)
                        | (3, INVALID_CANDIDATE_SSZ, false)
                        | (
                            3,
                            INVALID_EXECUTION_HASH
                                | INVALID_EXECUTION_BLOCK_SIZE
                                | INVALID_TRANSACTION_COUNT
                                | INVALID_KEY_REVEAL,
                            true
                        )
                ),
                "candidate encoding contradicts signed result"
            );
        }
        Ok(key)
    }
}

fn decision_deadline(
    original: u64,
    original_end: u64,
    reveal_window: u64,
    start: u64,
) -> anyhow::Result<u64> {
    use anyhow::{Context, ensure};
    ensure!(
        original.checked_add(reveal_window) == Some(original_end),
        "invalid selection window"
    );
    if start != original {
        let minimum = original_end
            .checked_add(NOTICE_LEAD_SECONDS)
            .context("minimum recovery window overflow")?;
        ensure!(start > minimum, "invalid recovery window");
    }
    start
        .checked_add(reveal_window)
        .context("decision deadline overflow")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn decision_deadline_uses_strict_recovery_and_checked_timestamps() {
        let max = u64::MAX;
        for (original, original_end, start, expected) in [
            (0, 2, 0, Ok(2)),
            (10, 12, 9, Err("invalid recovery window")),
            (10, 12, 11, Err("invalid recovery window")),
            (10, 12, 13, Err("invalid recovery window")),
            (10, 12, 14, Ok(16)),
            (10, 13, 10, Err("invalid selection window")),
            (max - 1, 0, max - 1, Err("invalid selection window")),
            (max - 2, max, 10, Err("minimum recovery window overflow")),
            (10, 12, max - 1, Err("decision deadline overflow")),
            (max - 2, max, max - 2, Ok(max)),
            (10, 12, max - 2, Ok(max)),
        ] {
            let actual = decision_deadline(original, original_end, 2, start);
            assert_eq!(
                actual.as_ref().map_err(|e| e.to_string()),
                expected.as_ref().map_err(|e| e.to_string())
            );
        }
    }

    #[test]
    fn validate_open_and_result_times() -> anyhow::Result<()> {
        let signed =
            ReplayRecord::decode_canonical(include_bytes!("../../../spec/testvectors/normal.ssz"))?;
        signed.replay_inputs().verify_execution_time()?;
        for case in [
            "zero", "early", "parent", "version", "header", "late", "overflow",
        ] {
            let mut input = signed.replay_inputs();
            match case {
                "zero" => {
                    input.open.parent.time = 0;
                    input.open.open_time = 0;
                    input.open.execution_time = 0;
                    input.header.execution_time = 0;
                    input.header.time = 1;
                }
                "early" => input.header.time = input.open.execution_time - 1,
                "parent" => input.open.parent.time = input.open.open_time + 1,
                "version" => input.open.protocol_version = crate::ProtocolVersion(2),
                "header" => input.header.execution_time += 1,
                "late" => {
                    input.open.execution_time = input.open.open_time + 2;
                    input.header.execution_time = input.open.execution_time;
                    input.header.time = input.open.execution_time;
                }
                _ => {
                    input.open.open_time = u64::MAX;
                    input.open.execution_time = u64::MAX;
                    input.header.execution_time = u64::MAX;
                    input.header.time = u64::MAX;
                }
            }
            assert!(input.verify_execution_time().is_err(), "{case}");
        }
        Ok(())
    }

    #[test]
    fn reconstructed_record_limit() {
        let mut signed =
            ReplayRecord::decode_canonical(include_bytes!("../../../spec/testvectors/normal.ssz"))
                .unwrap();
        signed.original_input = VariableList::new(vec![0; 1 << 20]).unwrap();
        let signature = Signature::new(vec![0; crate::MAX_NATIVE_SIGNATURE_BYTES]).unwrap();
        let signatures = vec![signature; BASE_REPLAY_SIGNATURE_COUNT];
        assert!(
            signed
                .replay_inputs()
                .with_witnesses(
                    &signatures,
                    signed.signer_keys.clone(),
                    VariableList::default()
                )
                .is_ok()
        );
        assert!(
            signed
                .replay_inputs()
                .with_witnesses(
                    &signatures[..1],
                    signed.signer_keys.clone(),
                    VariableList::default()
                )
                .is_err()
        );
        let mut extra = signatures.clone();
        extra.push(signatures[0].clone());
        assert!(
            signed
                .replay_inputs()
                .with_witnesses(&extra, signed.signer_keys.clone(), VariableList::default())
                .is_err()
        );
        assert_eq!(
            ReplayRecord::decode_canonical(&vec![0; MAX_RECORD_BYTES + 1])
                .unwrap_err()
                .to_string(),
            "oversized record"
        );
    }
}
