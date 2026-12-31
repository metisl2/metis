//! Canonical replay containers for the native consensus protocol.
use crate::{key_reveal::KeyRevealFaultLocator, payload::ObjectDescriptor};
use ssz_derive::{Decode, Encode};
use ssz_types::{
    VariableList,
    typenum::{U2, U16, U65536, U1048576, U8388608},
};
use tree_hash_derive::TreeHash;

type Root = [u8; 32];
pub const RESULT_PACING_SECONDS: u64 = 1;
const OPEN_TIME_HEADROOM_SECONDS: u64 = 8;
const BID_WINDOW_SECONDS: u64 = 2;
const SELECTION_WINDOW_SECONDS: u64 = 1;
const REVEAL_WINDOW_SECONDS: u64 = 2;
const NOTICE_LEAD_SECONDS: u64 = 1;
const BID_SIGNING: u8 = 2;
const BLOCK_SIGNING: u8 = 4;
// ResultHeader.Kind values on the wire.
pub const NORMAL: u8 = 1;
pub const NO_REVEAL: u8 = 2;
pub const INVALID_PAYLOAD: u8 = 3;
pub const INVALID_CANDIDATE_SSZ: u8 = 1;
pub const INVALID_EXECUTION_HASH: u8 = 2;
pub const INVALID_KEY_REVEAL: u8 = 3;
pub const INVALID_TRANSACTION_COUNT: u8 = 4;
pub const INVALID_EXECUTION_BLOCK_SIZE: u8 = 5;
pub const MIN_CANDIDATE_BYTES: u64 = 1 << 20;
pub const MAX_CANDIDATE_BYTES: u64 = 8 << 20;

pub use crate::signature::Signature;
pub(crate) const MAX_REPLAY_SIGNATURE_COUNT: usize = 2;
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
    pub transactions: VariableList<TransactionBytes, U65536>,
    pub key_reveals: VariableList<crate::key_reveal::KeyRevealCommitment, U16>,
}

/// Where an [`Input`] is in its canonical SSZ. A candidate is up to 8 MiB, and
/// a Guest pays for every copy of it.
#[derive(Debug)]
pub struct InputView {
    /// The ranges of the transactions in the bytes read.
    pub transactions: Vec<std::ops::Range<usize>>,
    pub key_reveals: VariableList<crate::key_reveal::KeyRevealCommitment, U16>,
}

impl InputView {
    /// The input `bytes` are the canonical encoding of, `None` if they are
    /// not one: the bytes that decode as an [`Input`] and that this input
    /// encodes to again.
    ///
    /// Both offsets of the container and those of the transactions are the
    /// ones an encoder writes, so every byte is an offset or belongs to
    /// exactly one item.
    pub fn from_canonical_ssz(bytes: &[u8]) -> Option<Self> {
        use ssz::{Decode, Encode};
        use ssz_types::typenum::Unsigned;

        let offset = |bytes: &[u8], index: usize| -> Option<usize> {
            let at = index.checked_mul(4)?;
            let word = bytes.get(at..at.checked_add(4)?)?;
            Some(u32::from_le_bytes(word.try_into().ok()?) as usize)
        };
        const LIST_AT: usize = 8;
        if offset(bytes, 0)? != LIST_AT {
            return None;
        }
        let reveals_at = offset(bytes, 1)?;
        let list = bytes.get(LIST_AT..reveals_at)?;
        let raw_reveals = bytes.get(reveals_at..)?;

        let mut transactions = Vec::new();
        if !list.is_empty() {
            let first = offset(list, 0)?;
            let count = first / 4;
            if first % 4 != 0 || !(1..=U65536::USIZE).contains(&count) || first > list.len() {
                return None;
            }
            transactions.reserve_exact(count);
            let mut start = first;

            for next in 1..=count {
                let end = if next == count {
                    list.len()
                } else {
                    offset(list, next)?
                };
                let transaction = list.get(start..end)?;
                if transaction.len() > U1048576::USIZE {
                    return None;
                }
                transactions.push(LIST_AT + start..LIST_AT + end);
                start = end;
            }
        }

        // At most 16 entries of 74 bytes.
        let key_reveals = VariableList::from_ssz_bytes(raw_reveals).ok()?;
        (key_reveals.as_ssz_bytes() == raw_reveals).then_some(Self {
            transactions,
            key_reveals,
        })
    }

    pub fn key_reveal_request_bytes(&self) -> Vec<u8> {
        use ssz::Encode;
        self.key_reveals.as_ssz_bytes()
    }
}

/// The candidate of a record, read, hashed and checked against the signed
/// payload once. Only [`ReplayInputs::candidate`] makes one, and it is only
/// about the record that made it.
#[derive(Debug)]
pub struct Candidate {
    /// The payload commitment the record signs.
    payload: Root,
    /// What the original bytes are described by.
    actual: ObjectDescriptor,
    /// `None` if the original bytes are not canonical SSZ.
    input: Option<InputView>,
}

impl Candidate {
    pub fn input(&self) -> Option<&InputView> {
        self.input.as_ref()
    }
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
#[derive(Clone, Debug, Decode, Encode, TreeHash)]
pub struct BuildContext {
    pub validator_key_id: Root,
    pub network_instance_id: Root,
    pub protocol_version: crate::ProtocolVersion,
    pub parent: Head,
    pub height: u64,
    pub open_time: u64,
    pub execution_time: u64,
    pub pacing: u64,
    pub publication_plan: Root,
    pub max_candidate_bytes: u64,
}

#[derive(Clone, Debug, Decode, Encode, TreeHash)]
pub struct AuctionProduction {
    pub attempt: u64,
    pub bid_deadline: u64,
    pub selection_deadline: u64,
    pub reveal_window: u64,
    pub bid: Bid,
    pub descriptor: ObjectDescriptor,
    pub selection: Selection,
    pub decision_window_start: u64,
    pub predicate: u8,
    pub evidence: DecisionEvidence,
}

impl AuctionProduction {
    pub fn open(&self, c: &BuildContext) -> Open {
        Open {
            validator_key_id: c.validator_key_id,
            network_instance_id: c.network_instance_id,
            protocol_version: c.protocol_version,
            parent: c.parent.clone(),
            height: c.height,
            attempt: self.attempt,
            open_time: c.open_time,
            execution_time: c.execution_time,
            bid_deadline: self.bid_deadline,
            selection_deadline: self.selection_deadline,
            reveal_window: self.reveal_window,
            pacing: c.pacing,
            publication_plan: c.publication_plan,
            max_candidate_bytes: c.max_candidate_bytes,
        }
    }
}

#[derive(Clone, Debug, Decode, Encode, TreeHash)]
pub struct ValidatorProduction {
    pub payload: Root,
}

#[derive(Clone, Debug, Decode, Encode)]
#[ssz(enum_behaviour = "union")]
#[expect(
    clippy::large_enum_variant,
    reason = "SSZ decodes the union inline and has no Box codec. Keep the auction path allocation-free."
)]
pub enum Production {
    Auction(AuctionProduction),
    Validator(ValidatorProduction),
}

#[derive(Clone, Debug, Encode, TreeHash)]
pub struct ResultBody {
    pub context: BuildContext,
    pub production: Production,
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
#[derive(Debug, Decode, Encode)]
pub struct ReplayRecord {
    pub replay: ReplayInputs,
    pub signatures: VariableList<Signature, U2>,
    pub signer_keys: VariableList<crate::SigningKey, U2>,
    pub key_reveal_witnesses: VariableList<crate::key_reveal::KeyRevealSidecar, U16>,
}

impl std::ops::Deref for ReplayRecord {
    type Target = ReplayInputs;
    fn deref(&self) -> &ReplayInputs {
        &self.replay
    }
}
impl std::ops::DerefMut for ReplayRecord {
    fn deref_mut(&mut self) -> &mut ReplayInputs {
        &mut self.replay
    }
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

impl tree_hash::TreeHash for Production {
    fn tree_hash_type() -> tree_hash::TreeHashType {
        tree_hash::TreeHashType::Container
    }

    fn tree_hash_packed_encoding(&self) -> tree_hash::PackedEncoding {
        unreachable!("production is not packed")
    }

    fn tree_hash_packing_factor() -> usize {
        unreachable!("production is not packed")
    }

    fn tree_hash_root(&self) -> tree_hash::Hash256 {
        let (selector, root) = match self {
            Self::Auction(a) => (0, a.tree_hash_root()),
            Self::Validator(v) => (1, v.tree_hash_root()),
        };
        tree_hash::mix_in_selector(&root, selector).expect("valid production selector")
    }
}

impl ssz::Decode for ResultBody {
    fn is_ssz_fixed_len() -> bool {
        false
    }

    fn from_ssz_bytes(bytes: &[u8]) -> Result<Self, ssz::DecodeError> {
        let mut builder = ssz::SszDecoderBuilder::new(bytes);
        builder.register_type::<BuildContext>()?;
        builder.register_type::<Production>()?;
        let mut decoder = builder.build()?;
        let body = Self {
            context: decoder.decode_next()?,
            production: decoder.decode_next()?,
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

    pub fn auction(&self) -> Option<&AuctionProduction> {
        match &self.production {
            Production::Auction(a) => Some(a),
            Production::Validator(_) => None,
        }
    }
    pub fn auction_mut(&mut self) -> Option<&mut AuctionProduction> {
        match &mut self.production {
            Production::Auction(a) => Some(a),
            Production::Validator(_) => None,
        }
    }
    pub fn predicate(&self) -> u8 {
        self.auction().map_or(0, |a| a.predicate)
    }
    pub fn attempt(&self) -> u64 {
        self.auction().map_or(0, |a| a.attempt)
    }
    pub fn key_reveal_fault(&self) -> anyhow::Result<Option<&KeyRevealFaultLocator>> {
        let Some(a) = self.auction() else {
            return Ok(None);
        };
        let fault = match &a.evidence {
            DecisionEvidence::None(_) => None,
            DecisionEvidence::Fault(fault) => Some(fault),
        };
        anyhow::ensure!(
            (a.predicate == INVALID_KEY_REVEAL) == fault.is_some()
                && fault.is_none_or(KeyRevealFaultLocator::valid),
            "invalid key reveal fault locator"
        );
        Ok(fault)
    }
}

#[derive(Clone, Debug, Decode, Encode)]
pub struct ReplayInputs {
    pub header: Header,
    pub body: ResultBody,
    pub original_input: CandidateBytes,
}

/// Derived in one pass from the original candidate and the transmitted fields.
/// Full SSZ inputs use the separate verification path and retain their commitments.
pub struct ReconstructedReplay {
    inputs: ReplayInputs,
    roles: Vec<AuthStatement>,
    reveals: Vec<KeyRevealAuthStatement>,
}

impl ReconstructedReplay {
    pub fn inputs(&self) -> &ReplayInputs {
        &self.inputs
    }
    pub fn into_inputs(self) -> ReplayInputs {
        self.inputs
    }
    pub fn block_id(&self) -> Root {
        self.roles[self.roles.len() - 1].object_id
    }
    pub fn reveal_keys(&self) -> impl Iterator<Item = (u16, Root)> + '_ {
        self.reveals.iter().map(|r| (r.algorithm, r.context.key_id))
    }
    pub fn auth_roots(&self) -> Vec<Root> {
        use tree_hash::TreeHash;
        self.roles
            .iter()
            .map(|r| r.tree_hash_root().0)
            .chain(self.reveals.iter().map(|r| r.tree_hash_root().0))
            .collect()
    }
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

/// A supported Open selected by a client or authenticated Witness schedule.
/// Keep the network and time bound to the derived version across reconstruction.
pub struct ScheduledOpen {
    network: Root,
    execution_time: u64,
    version: crate::ProtocolVersion,
}

impl ScheduledOpen {
    pub fn new(schedule: crate::ReplaySchedule<'_>, execution_time: u64) -> anyhow::Result<Self> {
        Ok(Self {
            network: schedule.network().0,
            execution_time,
            version: schedule.open_rules(execution_time)?.protocol_version,
        })
    }

    pub fn version(&self) -> crate::ProtocolVersion {
        self.version
    }
}

impl ReplayInputs {
    /// Fill fields omitted by the DA projection. Derive all identities locally;
    /// callers supply only retained fields and the selected schedule.
    pub fn reconstruct(mut self, open: ScheduledOpen) -> anyhow::Result<ReconstructedReplay> {
        use anyhow::{Context, ensure};
        use tree_hash::TreeHash;
        self.verify_open(open)?;
        self.body.key_reveal_fault()?;
        let c = &self.body.context;
        let h = &mut self.header;
        ensure!(
            c.height.checked_sub(1) == Some(c.parent.h)
                && h.height == c.height
                && h.network_instance_id == c.network_instance_id
                && h.parent_id == c.parent.block_id
                && c.pacing == RESULT_PACING_SECONDS
                && (MIN_CANDIDATE_BYTES..=MAX_CANDIDATE_BYTES).contains(&c.max_candidate_bytes),
            "invalid compact context"
        );
        ensure!(
            (h.kind == NO_REVEAL) == self.original_input.is_empty()
                && self.original_input.len() as u64 <= c.max_candidate_bytes,
            "invalid delivery length"
        );
        let mut bid_identity = None;
        let payload = match &mut self.body.production {
            Production::Validator(v) => {
                ensure!(h.kind == NORMAL, "validator may only produce NORMAL");
                v.payload = crate::payload::payload_commitment(
                    crate::Hash(c.tree_hash_root().0),
                    ObjectDescriptor::candidate(&self.original_input),
                    &[],
                )
                .0;
                v.payload
            }
            Production::Auction(a) => {
                (a.bid_deadline, a.selection_deadline) = auction_deadlines(c.open_time, a.attempt)?;
                a.reveal_window = REVEAL_WINDOW_SECONDS;
                let signed = a.selection.signed_time;
                ensure!(
                    (a.bid_deadline..=a.selection_deadline).contains(&signed),
                    "invalid selection window"
                );
                a.selection.reveal_deadline = signed
                    .checked_add(a.reveal_window)
                    .context("reveal overflow")?;
                let end = decision_deadline(
                    signed,
                    a.selection.reveal_deadline,
                    a.reveal_window,
                    a.decision_window_start,
                )?;
                ensure!(
                    h.time >= a.decision_window_start && (h.kind != NO_REVEAL || h.time >= end),
                    "premature auction result"
                );
                if h.kind != NO_REVEAL {
                    a.descriptor = ObjectDescriptor::candidate(&self.original_input);
                }
                ensure!(
                    a.descriptor.is_candidate(c.max_candidate_bytes),
                    "invalid candidate descriptor"
                );
                let id = a.open(c).auction_id();
                a.bid.auction_id = id.0;
                a.bid.payload = crate::payload::payload_commitment(id, a.descriptor, &[]).0;
                let root = a.bid.tree_hash_root().0;
                let bid_id = auction_id_for(b"METIS_BID_ID", root);
                bid_identity = Some((root, bid_id));
                a.selection.auction_id = id.0;
                a.selection.winning_bid = bid_id;
                h.execution_hash = if h.kind == NORMAL {
                    a.bid.execution_hash
                } else {
                    c.parent.execution_hash
                };
                a.bid.payload
            }
        };
        h.body_root = self.body.root();
        let input = InputView::from_canonical_ssz(&self.original_input);
        let reveals = self.reveal_inputs(payload, input.as_ref())?;
        let roles = self.role_inputs(bid_identity);
        Ok(ReconstructedReplay {
            inputs: self,
            roles,
            reveals,
        })
    }

    // ReplayInputs has offsets for the body and original input. ResultBody
    // has an offset and a union selector for Production.
    fn framing_bytes() -> usize {
        use ssz::Encode;
        Header::ssz_fixed_len()
            + 2 * ssz::BYTES_PER_LENGTH_OFFSET
            + BuildContext::ssz_fixed_len()
            + ssz::BYTES_PER_LENGTH_OFFSET
            + ssz::BYTES_PER_UNION_SELECTOR
    }

    /// Decode exactly the canonical encoding: the bytes that decode and that
    /// the result encodes to again.
    ///
    /// The candidate is the last field and takes the bytes from its offset
    /// to the end, whatever they are. So only what is before it is encoded
    /// again, and the candidate, nearly all of a record, is copied once.
    pub fn decode_canonical(bytes: &[u8]) -> anyhow::Result<Self> {
        use anyhow::{Context, anyhow, ensure};
        use ssz::{Decode, Encode};

        let at = <Header as Decode>::ssz_fixed_len() + ssz::BYTES_PER_LENGTH_OFFSET;
        let offset = bytes
            .get(at..at + ssz::BYTES_PER_LENGTH_OFFSET)
            .context("invalid replay inputs: truncated")?;
        let offset = usize::try_from(u32::from_le_bytes(offset.try_into()?))?;
        let (head, candidate) = bytes
            .split_at_checked(offset)
            .context("invalid replay inputs: candidate out of bounds")?;

        let mut inputs =
            Self::from_ssz_bytes(head).map_err(|e| anyhow!("invalid replay inputs: {e:?}"))?;
        ensure!(inputs.as_ssz_bytes() == head, "noncanonical replay inputs");
        inputs.original_input = CandidateBytes::from_ssz_bytes(candidate)
            .map_err(|e| anyhow!("invalid replay inputs: {e:?}"))?;
        Ok(inputs)
    }

    /// Minimum framing for a Validator record, excluding candidate bytes.
    pub fn minimum_ssz_bytes() -> usize {
        use ssz::Encode;
        Self::framing_bytes() + ValidatorProduction::ssz_fixed_len()
    }

    /// Auction framing with an empty evidence union, excluding candidate bytes.
    pub fn auction_ssz_bytes() -> usize {
        use ssz::Encode;
        Self::framing_bytes()
            + 4 * u64::ssz_fixed_len()
            + Bid::ssz_fixed_len()
            + ObjectDescriptor::ssz_fixed_len()
            + Selection::ssz_fixed_len()
            + u64::ssz_fixed_len()
            + u8::ssz_fixed_len()
            + ssz::BYTES_PER_LENGTH_OFFSET
            + DecisionEvidence::None([]).ssz_bytes_len()
    }

    pub fn signature_count(&self) -> usize {
        1 + usize::from(self.body.auction().is_some())
    }

    /// Standalone native verification uses the registered client release.
    pub fn verify_execution_time(&self) -> anyhow::Result<()> {
        self.verify_scheduled_time(crate::ReplaySchedule::client(
            self.body.context.network_instance_id.into(),
        ))
    }

    /// State replay also authenticates the parent's execution timestamp.
    pub fn verify_scheduled_time(&self, schedule: crate::ReplaySchedule<'_>) -> anyhow::Result<()> {
        self.verify_open(ScheduledOpen::new(
            schedule,
            self.body.context.execution_time,
        )?)
    }

    fn verify_open(&self, open: ScheduledOpen) -> anyhow::Result<()> {
        let o = &self.body.context;
        let h = &self.header;
        // Even a zero-time Genesis requires T_exec >= parentEL.timestamp + 1.
        anyhow::ensure!(
            o.network_instance_id == open.network
                && o.execution_time > 0
                && o.execution_time == open.execution_time
                && o.protocol_version == open.version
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
        self.body.key_reveal_fault()?;
        anyhow::ensure!(
            self.body.root() == self.header.body_root,
            "record differs from committed body"
        );
        Ok(())
    }

    /// Read the candidate and check it against the signed payload.
    pub fn candidate(&self) -> anyhow::Result<Candidate> {
        use anyhow::ensure;
        use tree_hash::TreeHash;
        let c = &self.body.context;
        let actual = ObjectDescriptor::candidate(&self.original_input);
        let (binding, descriptor, payload) = match &self.body.production {
            Production::Validator(v) => {
                ensure!(
                    self.header.kind == NORMAL,
                    "validator may only produce NORMAL"
                );
                (crate::Hash(c.tree_hash_root().0), actual, v.payload)
            }
            Production::Auction(a) => {
                let auction = a.open(c).auction_id();
                ensure!(a.bid.auction_id == auction.0, "incorrect auction ID");
                ensure!(
                    if self.header.kind == NO_REVEAL {
                        self.original_input.is_empty()
                    } else {
                        a.descriptor == actual
                    },
                    "unattributable reveal bytes"
                );
                (auction, a.descriptor, a.bid.payload)
            }
        };
        ensure!(
            descriptor.is_candidate(c.max_candidate_bytes),
            "invalid candidate descriptor"
        );
        ensure!(
            crate::payload::payload_commitment(binding, descriptor, &[]).0 == payload,
            "signed payload mismatch"
        );
        Ok(Candidate {
            payload,
            actual,
            input: InputView::from_canonical_ssz(&self.original_input),
        })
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
            signatures.len() == self.signature_count()
                && signer_keys.len() == self.signature_count(),
            "incomplete native signature witness"
        );
        self.body.key_reveal_fault()?;
        use ssz::Encode as _;
        let record = ReplayRecord {
            replay: self,
            signatures: VariableList::new(signatures.to_vec())
                .map_err(|_| anyhow::anyhow!("too many signatures"))?,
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
        self.obligations(&self.candidate()?)
    }

    /// [`auth_roots`](Self::auth_roots) from this record's checked candidate.
    pub fn obligations(&self, candidate: &Candidate) -> anyhow::Result<Vec<Root>> {
        use tree_hash::TreeHash;
        let mut roots: Vec<_> = self
            .auth_statements()?
            .iter()
            .map(|statement| statement.tree_hash_root().0)
            .collect();
        roots.extend(
            self.key_reveal_inputs(candidate)?
                .into_iter()
                .map(|statement| statement.tree_hash_root().0),
        );
        Ok(roots)
    }

    /// Detached witnesses use the exact checked prefix, including a possible
    /// terminal negative cryptographic obligation.
    pub fn key_reveal_witness_count(&self, candidate: &Candidate) -> anyhow::Result<usize> {
        Ok(self.key_reveal_inputs(candidate)?.len())
    }

    /// Required DA openings for this NORMAL candidate, including keys whose
    /// authenticated requests are rejected by business rules.
    pub fn normal_reveal_keys(
        &self,
        candidate: &Candidate,
    ) -> anyhow::Result<impl Iterator<Item = (u16, Root)> + use<>> {
        anyhow::ensure!(self.header.kind == NORMAL, "expected NORMAL replay record");
        Ok(self
            .key_reveal_inputs(candidate)?
            .into_iter()
            .map(|statement| (statement.algorithm, statement.context.key_id)))
    }

    pub(crate) fn key_reveal_auth_inputs(&self) -> anyhow::Result<Vec<KeyRevealAuthStatement>> {
        self.key_reveal_inputs(&self.candidate()?)
    }

    fn key_reveal_inputs(
        &self,
        candidate: &Candidate,
    ) -> anyhow::Result<Vec<KeyRevealAuthStatement>> {
        self.reveal_inputs(candidate.payload, candidate.input.as_ref())
    }

    fn reveal_inputs(
        &self,
        payload: Root,
        input: Option<&InputView>,
    ) -> anyhow::Result<Vec<KeyRevealAuthStatement>> {
        use crate::key_reveal::{KeyRevealFaultStage, KeyRevealOutcome};
        use anyhow::{Context, anyhow, ensure};

        match (self.header.kind, self.body.predicate()) {
            (NO_REVEAL, 0) if self.original_input.is_empty() => return Ok(Vec::new()),
            (INVALID_PAYLOAD, INVALID_CANDIDATE_SSZ) => return Ok(Vec::new()),
            (NORMAL, 0)
            | (INVALID_PAYLOAD, INVALID_TRANSACTION_COUNT)
            | (
                INVALID_PAYLOAD,
                INVALID_EXECUTION_HASH | INVALID_EXECUTION_BLOCK_SIZE | INVALID_KEY_REVEAL,
            ) => {}
            _ => {
                return Err(anyhow!(
                    "result differs from key reveal authentication schema"
                ));
            }
        }
        let input = input.context("invalid key reveal authentication candidate")?;
        if self.body.predicate() == INVALID_TRANSACTION_COUNT {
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
        let open = &self.body.context;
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
                    attempt: self.body.attempt(),
                    purpose: crate::key_reveal::KEY_REVEAL_POP_SIGNING,
                    entity: entry.sequence,
                    key_id: entry.key_id,
                    object_id: payload,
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
        use tree_hash::TreeHash;
        Ok(self.role_inputs(self.body.auction().map(|a| {
            let root = a.bid.tree_hash_root().0;
            (root, auction_id_for(b"METIS_BID_ID", root))
        })))
    }

    fn role_inputs(&self, bid_identity: Option<(Root, Root)>) -> Vec<AuthStatement> {
        use crate::{Hash, HeaderRoot, derive_block_id};
        use tree_hash::TreeHash;
        let o = &self.body.context;
        let mut statements = Vec::with_capacity(MAX_REPLAY_SIGNATURE_COUNT);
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
                attempt: self.body.attempt(),
                purpose,
                entity,
                key_id,
                object_id,
                digest,
            })
        };
        let key = o.validator_key_id;
        if let (Some(auction), Some((root, id))) = (self.body.auction(), bid_identity) {
            let bid = &auction.bid;
            add(
                BID_SIGNING,
                b"METIS_BID_SIGN",
                bid.sequencer_index,
                bid.sequencer_key_id,
                id,
                root,
            );
        }
        let header = self.header.tree_hash_root().0;
        add(
            BLOCK_SIGNING,
            b"METIS_BLOCK_SIGN",
            0,
            key,
            derive_block_id(HeaderRoot(Hash(header))).0.0,
            header,
        );
        statements
    }
}

impl Open {
    pub fn auction_id(&self) -> crate::Hash {
        let build_domain = crate::payload::domain(b"METIS_BUILD_CONTEXT");
        let build =
            crate::keccak256(&[&build_domain[..], &ssz::Encode::as_ssz_bytes(self)].concat());
        let auction_domain = crate::payload::domain(b"METIS_AUCTION_ID");
        crate::keccak256(
            &[
                &auction_domain[..],
                &self.network_instance_id,
                &self.height.to_le_bytes(),
                &self.parent.block_id,
                &self.attempt.to_le_bytes(),
                &build.0,
            ]
            .concat(),
        )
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
        ensure!(
            record.signatures.len() == record.signature_count()
                && record.signer_keys.len() == record.signature_count(),
            "incorrect role witness count"
        );
        Ok(record)
    }

    pub fn replay_inputs(&self) -> ReplayInputs {
        self.replay.clone()
    }

    pub fn head(&self, e: u64, execution_root: Root) -> Head {
        self.header.head(e, execution_root)
    }

    pub fn signatures(&self) -> Vec<&[u8]> {
        self.signatures.iter().map(|s| &s[..]).collect()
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
        )?;
        Ok(())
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
    /// Returns the candidate that was checked.
    pub fn authenticate_signed<'a>(
        &self,
        parent: &Head,
        identity: ReplayIdentity<'_>,
        validator: &crate::KeyRecord,
        bidder: impl Fn(&Bid) -> anyhow::Result<&'a crate::KeyRecord>,
        signatures: &[&[u8]],
        signer_keys: &[crate::SigningKey],
    ) -> anyhow::Result<Candidate> {
        use anyhow::ensure;
        let (key, candidate) = self.check_roles(parent, identity, validator, bidder)?;
        let policy = crate::SignaturePolicy::signing(self.body.context.protocol_version)?;
        let statements = self.auth_statements()?;
        ensure!(
            signatures.len() == statements.len() && signer_keys.len() == statements.len(),
            "incomplete raw signatures"
        );
        for (statement, signature) in statements.iter().zip(signatures) {
            let (record, signer) = match statement.purpose {
                BID_SIGNING => (
                    key.ok_or_else(|| anyhow::anyhow!("missing bidder"))?,
                    &signer_keys[0],
                ),
                BLOCK_SIGNING => (validator, &signer_keys[statements.len() - 1]),
                _ => anyhow::bail!("invalid signer purpose"),
            };
            ensure!(
                record.algorithm == signer.algorithm
                    && record.key_id == signer.id(self.body.context.network_instance_id),
                "public key differs from authenticated role"
            );
            ensure!(
                policy.verify(signer, &statement.digest, signature),
                "invalid native signature"
            );
        }
        Ok(candidate)
    }

    /// Check structure and historical role bindings before deriving State obligations.
    /// The caller supplies the authenticated common parent, actual parent EL timestamp and native roles.
    pub fn authenticate_roles<'a>(
        &self,
        parent: &Head,
        identity: ReplayIdentity<'_>,
        validator: &crate::KeyRecord,
        bidder: impl Fn(&Bid) -> anyhow::Result<&'a crate::KeyRecord>,
    ) -> anyhow::Result<Option<&'a crate::KeyRecord>> {
        Ok(self.check_roles(parent, identity, validator, bidder)?.0)
    }

    /// [`authenticate_roles`](Self::authenticate_roles), then
    /// [`auth_roots`](Self::auth_roots), from the candidate returned with them.
    pub fn authenticate_obligations<'a>(
        &self,
        parent: &Head,
        identity: ReplayIdentity<'_>,
        validator: &crate::KeyRecord,
        bidder: impl Fn(&Bid) -> anyhow::Result<&'a crate::KeyRecord>,
    ) -> anyhow::Result<(Vec<Root>, Candidate)> {
        let (_, candidate) = self.check_roles(parent, identity, validator, bidder)?;
        Ok((self.obligations(&candidate)?, candidate))
    }

    fn check_roles<'a>(
        &self,
        parent: &Head,
        ReplayIdentity {
            schedule,
            parent_execution_time,
        }: ReplayIdentity<'_>,
        validator: &crate::KeyRecord,
        bidder: impl Fn(&Bid) -> anyhow::Result<&'a crate::KeyRecord>,
    ) -> anyhow::Result<(Option<&'a crate::KeyRecord>, Candidate)> {
        use anyhow::{Context, ensure};
        let h = &self.header;
        let height = parent
            .h
            .checked_add(1)
            .context("consensus height overflow")?;
        ensure!(
            &self.body.context.parent == parent && h.parent_id == parent.block_id,
            "signed parent mismatch"
        );
        ensure!(
            h.height == height && self.body.context.height == height && h.time > parent.time,
            "signed height or time mismatch"
        );
        let instance = schedule.network().0;
        ensure!(
            h.network_instance_id == instance && self.body.context.network_instance_id == instance,
            "signed instance mismatch"
        );
        let o = &self.body.context;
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
            o.pacing == RESULT_PACING_SECONDS
                && (MIN_CANDIDATE_BYTES..=MAX_CANDIDATE_BYTES).contains(&o.max_candidate_bytes),
            "invalid build context"
        );
        self.verify_body_commitments()?;
        let candidate = self.candidate()?;
        if h.kind == NORMAL {
            ensure!(
                parent.e.checked_add(1).is_some(),
                "execution height overflow"
            );
        }
        let Some(body) = self.body.auction() else {
            ensure!(candidate.input.is_some(), "invalid Validator candidate");
            return Ok((None, candidate));
        };
        let o = body.open(o);
        ensure!(
            auction_deadlines(o.open_time, o.attempt)? == (o.bid_deadline, o.selection_deadline)
                && o.reveal_window == REVEAL_WINDOW_SECONDS,
            "invalid frozen Open context"
        );
        match h.kind {
            NORMAL => ensure!(
                body.predicate == 0 && body.bid.execution_hash == h.execution_hash,
                "invalid NORMAL execution anchor"
            ),
            NO_REVEAL | INVALID_PAYLOAD => ensure!(
                h.execution_hash == parent.execution_hash,
                "CL-only execution anchor changed"
            ),
            _ => anyhow::bail!("unsupported result kind"),
        }
        ensure!(
            body.selection.auction_id == body.bid.auction_id,
            "signed auction ID mismatch"
        );
        let bid = &body.bid;
        let key = bidder(bid)?;
        ensure!(
            key.key_id == bid.sequencer_key_id && policy.allows(key.algorithm),
            "bid KeyID differs from parent binding"
        );
        ensure!(
            body.selection.winning_bid == bid.id(),
            "signed selection mismatch"
        );
        ensure!(
            (o.bid_deadline..=o.selection_deadline).contains(&body.selection.signed_time),
            "invalid selection window"
        );
        let start = body.decision_window_start;
        let end = decision_deadline(
            body.selection.signed_time,
            body.selection.reveal_deadline,
            o.reveal_window,
            start,
        )?;
        ensure!(
            h.time >= start && (h.kind != NO_REVEAL || h.time >= end),
            "result before authorized window"
        );
        if h.kind == NO_REVEAL {
            ensure!(body.predicate == 0, "invalid NO_REVEAL input");
        } else {
            ensure!(
                !self.original_input.is_empty() && body.descriptor == candidate.actual,
                "unattributable reveal bytes"
            );
            ensure!(
                matches!(
                    (h.kind, body.predicate, candidate.input.is_some()),
                    (NORMAL, 0, true)
                        | (INVALID_PAYLOAD, INVALID_CANDIDATE_SSZ, false)
                        | (
                            INVALID_PAYLOAD,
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
        Ok((Some(key), candidate))
    }
}

fn auction_deadlines(open_time: u64, attempt: u64) -> anyhow::Result<(u64, u64)> {
    anyhow::ensure!(
        attempt != 0 && open_time.checked_add(OPEN_TIME_HEADROOM_SECONDS).is_some(),
        "invalid frozen Open context"
    );
    let bid = open_time + BID_WINDOW_SECONDS;
    Ok((bid, bid + SELECTION_WINDOW_SECONDS))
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

    /// The definition [`InputView::from_canonical_ssz`] is held to.
    fn decoded_canonical(bytes: &[u8]) -> Option<Input> {
        use ssz::{Decode, Encode};
        Input::from_ssz_bytes(bytes)
            .ok()
            .filter(|input| input.as_ssz_bytes() == bytes)
    }

    fn assert_same_reading(bytes: &[u8]) -> bool {
        let expected = decoded_canonical(bytes);
        let actual = InputView::from_canonical_ssz(bytes);
        assert_eq!(actual.is_some(), expected.is_some(), "{bytes:02x?}");

        if let (Some(actual), Some(expected)) = (actual, expected) {
            let transactions: Vec<&[u8]> = expected.transactions.iter().map(|t| &t[..]).collect();
            let ranges = actual.transactions.iter().cloned();
            assert_eq!(ranges.map(|r| &bytes[r]).collect::<Vec<_>>(), transactions);
            assert_eq!(actual.key_reveals, expected.key_reveals);
            assert_eq!(
                actual.key_reveal_request_bytes(),
                expected.key_reveal_request_bytes()
            );
            return true;
        }
        false
    }

    #[test]
    fn an_input_is_read_in_place_as_it_decodes() {
        use ssz::Encode;

        // xorshift: the same cases every run.
        let mut state = 0x9e37_79b9_7f4a_7c15u64;
        let mut next = |below: usize| {
            state ^= state << 13;
            state ^= state >> 7;
            state ^= state << 17;
            (state % below as u64) as usize
        };
        let (mut accepted, mut rejected) = (0, 0);

        for _ in 0..3_000 {
            let transactions: Vec<TransactionBytes> = (0..next(5))
                .map(|_| {
                    VariableList::new((0..next(9)).map(|_| next(256) as u8).collect()).unwrap()
                })
                .collect();
            let key_reveals = (0..next(3))
                .map(|_| crate::key_reveal::KeyRevealCommitment {
                    sequence: next(1 << 20) as u64,
                    algorithm: next(4) as u16,
                    key_id: [next(256) as u8; 32],
                    pop_commitment: [next(256) as u8; 32],
                })
                .collect();
            let bytes = Input {
                transactions: VariableList::new(transactions).unwrap(),
                key_reveals: VariableList::new(key_reveals).unwrap(),
            }
            .as_ssz_bytes();
            assert!(assert_same_reading(&bytes));

            // Offsets are where a reading can go wrong: change those most.
            for _ in 0..20 {
                let mut changed = bytes.clone();
                match next(4) {
                    0 => changed.truncate(next(bytes.len())),
                    1 => changed.extend((0..=next(80)).map(|_| 0)),
                    2 => {
                        let at = next(changed.len());
                        changed[at] = next(256) as u8;
                    }
                    _ => {
                        let at = next(changed.len().min(32) / 4) * 4;
                        let by = next(17) as u8;
                        changed[at] = changed[at].wrapping_add(by).wrapping_sub(8);
                    }
                }
                if assert_same_reading(&changed) {
                    accepted += 1;
                } else {
                    rejected += 1;
                }
            }
        }
        assert!(
            accepted > 1_000 && rejected > 1_000,
            "{accepted} {rejected}"
        );

        // Every short string of the bytes offsets are made of.
        for len in 0..=9u32 {
            for code in 0..4u32.pow(len) {
                let bytes: Vec<u8> = (0..len)
                    .map(|i| [0, 4, 8, 9][(code / 4u32.pow(i) % 4) as usize])
                    .collect();
                assert_same_reading(&bytes);
            }
        }
    }

    #[test]
    fn an_input_read_in_place_keeps_the_limits() {
        // One transaction of `length` bytes.
        let one = |length: usize| {
            let mut bytes = Vec::new();
            bytes.extend(8u32.to_le_bytes());
            bytes.extend((12 + length as u32).to_le_bytes());
            bytes.extend(4u32.to_le_bytes());
            bytes.resize(12 + length, 7);
            bytes
        };
        assert!(assert_same_reading(&one(1 << 20)));
        assert!(!assert_same_reading(&one((1 << 20) + 1)));

        // `count` empty transactions.
        let many = |count: u32| {
            let mut bytes = Vec::new();
            bytes.extend(8u32.to_le_bytes());
            bytes.extend((8 + 4 * count).to_le_bytes());
            bytes.extend((0..count).flat_map(|_| (4 * count).to_le_bytes()));
            bytes
        };
        assert!(assert_same_reading(&many(1 << 16)));
        assert!(!assert_same_reading(&many((1 << 16) + 1)));

        // `count` key reveals and no transaction.
        let reveals = |count: usize| {
            let mut bytes = [8u32.to_le_bytes(), 8u32.to_le_bytes()].concat();
            bytes.resize(8 + 74 * count, 1);
            bytes
        };
        assert!(assert_same_reading(&reveals(16)));
        assert!(!assert_same_reading(&reveals(17)));
    }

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
        let context = &signed.body.context;
        let schedule = crate::ReplaySchedule::client(context.network_instance_id.into());
        let wrong_time = ScheduledOpen::new(schedule, context.execution_time + 1)?;
        assert!(signed.replay_inputs().reconstruct(wrong_time).is_err());
        let mut other = signed.replay_inputs();
        other.header.network_instance_id[0] ^= 1;
        other.body.context.network_instance_id = other.header.network_instance_id;
        let open = ScheduledOpen::new(schedule, context.execution_time)?;
        assert!(other.reconstruct(open).is_err());
        for case in [
            "zero", "early", "parent", "version", "header", "late", "overflow",
        ] {
            let mut input = signed.replay_inputs();
            match case {
                "zero" => {
                    input.body.context.parent.time = 0;
                    input.body.context.open_time = 0;
                    input.body.context.execution_time = 0;
                    input.header.execution_time = 0;
                    input.header.time = 1;
                }
                "early" => input.header.time = input.body.context.execution_time - 1,
                "parent" => input.body.context.parent.time = input.body.context.open_time + 1,
                "version" => input.body.context.protocol_version = crate::ProtocolVersion(2),
                "header" => input.header.execution_time += 1,
                "late" => {
                    input.body.context.execution_time = input.body.context.open_time + 2;
                    input.header.execution_time = input.body.context.execution_time;
                    input.header.time = input.body.context.execution_time;
                }
                _ => {
                    input.body.context.open_time = u64::MAX;
                    input.body.context.execution_time = u64::MAX;
                    input.header.execution_time = u64::MAX;
                    input.header.time = u64::MAX;
                }
            }
            assert!(input.verify_execution_time().is_err(), "{case}");
        }
        Ok(())
    }

    #[test]
    fn replay_inputs_decode_as_their_encoding() {
        use ssz::{Decode, Encode};

        let check = |bytes: &[u8]| {
            let expected = ReplayInputs::from_ssz_bytes(bytes)
                .ok()
                .filter(|inputs| inputs.as_ssz_bytes() == bytes);
            let actual = ReplayInputs::decode_canonical(bytes).ok();
            assert_eq!(actual.is_some(), expected.is_some());
            if let Some(actual) = &actual {
                assert_eq!(actual.as_ssz_bytes(), bytes);
            }
            actual.is_some()
        };
        let signed =
            ReplayRecord::decode_canonical(include_bytes!("../../../spec/testvectors/normal.ssz"))
                .unwrap();
        let bytes = signed.replay_inputs().as_ssz_bytes();
        assert!(check(&bytes));

        // Every truncation, and every byte before the candidate changed by
        // each of these: all the offsets and union selectors are there.
        let head = bytes.len() - signed.original_input.len();
        let mut accepted = 0;
        for len in 0..bytes.len() {
            accepted += usize::from(check(&bytes[..len]));
        }
        for at in 0..head {
            for by in [1, 4, 8, 0x80, 0xfc, 0xff] {
                let mut changed = bytes.clone();
                changed[at] = changed[at].wrapping_add(by);
                accepted += usize::from(check(&changed));
            }
        }
        assert!(accepted > 1_000, "{accepted}");
        assert!(check(&[&bytes[..], &[0; 9]].concat()));

        // The candidate at its limit, and one byte over it.
        let mut most = bytes[..head].to_vec();
        most.resize(head + (8 << 20), 1);
        assert!(check(&most));
        most.push(1);
        assert!(!check(&most));
    }

    #[test]
    fn reconstructed_record_limit() {
        let mut signed =
            ReplayRecord::decode_canonical(include_bytes!("../../../spec/testvectors/normal.ssz"))
                .unwrap();
        signed.original_input = VariableList::new(vec![0; 1 << 20]).unwrap();
        let signature = Signature::new(vec![0; crate::MAX_NATIVE_SIGNATURE_BYTES]).unwrap();
        let signatures = vec![signature; MAX_REPLAY_SIGNATURE_COUNT];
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
