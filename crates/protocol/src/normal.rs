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
pub const INVALID_TRANSACTION: u8 = 6;
pub const MIN_TRANSACTIONS: u64 = 1024;
pub const MAX_TRANSACTIONS: u64 = 65536;

/// Check the descriptor before expanding a segment. The State relation also
/// checks the real transaction limit and the full private list.
pub fn invalid_extent(
    predicate: u8,
    fault: Option<&KeyRevealFaultLocator>,
    length: u64,
    tail: usize,
    transaction_limit: u64,
) -> anyhow::Result<()> {
    use crate::key_reveal::{
        KeyRevealCommitment, KeyRevealFaultStage, MAX_KEY_REVEALS_PER_CANDIDATE,
    };
    use anyhow::ensure;
    let size = <KeyRevealCommitment as ssz::Decode>::ssz_fixed_len();
    ensure!(
        tail.is_multiple_of(size) && tail / size <= usize::from(MAX_KEY_REVEALS_PER_CANDIDATE),
        "invalid commitment list"
    );
    ensure!(
        fault.is_some() == (predicate == INVALID_KEY_REVEAL),
        "unexpected fault evidence"
    );
    let minimum = match predicate {
        INVALID_CANDIDATE_SSZ if tail == 0 => 1,
        INVALID_TRANSACTION_COUNT if tail == 0 && transaction_limit < MAX_TRANSACTIONS => {
            8 + 4 * (transaction_limit as usize + 1)
        }
        INVALID_KEY_REVEAL => {
            let f = fault
                .filter(|f| f.valid())
                .ok_or_else(|| anyhow::anyhow!("invalid key reveal fault locator"))?;
            ensure!(
                tail / size
                    == usize::from(f.index)
                        + usize::from(f.stage >= KeyRevealFaultStage::PublicKey as u8),
                "invalid commitment list"
            );
            8 + size * (usize::from(f.index) + 1)
        }
        INVALID_TRANSACTION => 12 + tail,
        INVALID_EXECUTION_HASH | INVALID_EXECUTION_BLOCK_SIZE => 8 + tail,
        _ => anyhow::bail!("invalid predicate or tail"),
    };
    ensure!(
        length >= minimum as u64 && length <= MAX_CANDIDATE_BYTES,
        "impossible candidate length"
    );
    Ok(())
}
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
    replay: NativeReplay,
    pub signatures: VariableList<Signature, U2>,
    pub signer_keys: VariableList<crate::SigningKey, U2>,
    pub key_reveal_witnesses: VariableList<crate::key_reveal::KeyRevealSidecar, U16>,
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

type Commitments = VariableList<crate::key_reveal::KeyRevealCommitment, U16>;

#[derive(Debug, Decode)]
struct ReplayWire {
    header: Header,
    body: ResultBody,
    tail: CandidateBytes,
}

// The selector is already in Header.Kind. Neither enum adds a wire byte.
#[derive(Debug)]
enum PublicInput {
    Normal { raw: CandidateBytes, parsed: Input },
    NoReveal,
    Invalid(Commitments),
}

/// Shared, immutable fields. Execution and public folding require distinct
/// record types even where their serialized values coincide.
#[derive(Debug, Clone)]
pub struct ReplayFields {
    pub header: Header,
    pub body: ResultBody,
}

#[derive(Debug)]
pub struct PublicReplay {
    fields: ReplayFields,
    input: PublicInput,
}

#[derive(Debug)]
pub struct NativeReplay {
    public: PublicReplay,
    // A malformed delivery owns bytes but has no canonical parse. Both
    // isolated parents borrow the same input for this height.
    invalid_original: Option<(CandidateBytes, Option<Input>)>,
}

impl std::ops::Deref for PublicReplay {
    type Target = ReplayFields;
    fn deref(&self) -> &ReplayFields {
        &self.fields
    }
}

impl std::ops::Deref for NativeReplay {
    type Target = ReplayFields;
    fn deref(&self) -> &ReplayFields {
        &self.public.fields
    }
}

impl std::ops::Deref for ReplayRecord {
    type Target = NativeReplay;
    fn deref(&self) -> &NativeReplay {
        &self.replay
    }
}

impl ssz::Encode for PublicInput {
    fn is_ssz_fixed_len() -> bool {
        false
    }
    fn ssz_bytes_len(&self) -> usize {
        match self {
            Self::Normal { raw: bytes, .. } => bytes.len(),
            Self::NoReveal => 0,
            Self::Invalid(list) => list.ssz_bytes_len(),
        }
    }
    fn ssz_append(&self, buf: &mut Vec<u8>) {
        match self {
            Self::Normal { raw: bytes, .. } => buf.extend_from_slice(bytes),
            Self::NoReveal => (),
            Self::Invalid(list) => list.ssz_append(buf),
        }
    }
}

#[derive(Encode)]
struct ReplayView<'a, T: ssz::Encode> {
    header: &'a Header,
    body: &'a ResultBody,
    tail: &'a T,
}

impl PublicReplay {
    fn view(&self) -> ReplayView<'_, PublicInput> {
        ReplayView {
            header: &self.header,
            body: &self.body,
            tail: &self.input,
        }
    }

    fn from_wire(w: ReplayWire) -> anyhow::Result<Self> {
        use ssz::Decode;
        let fields = ReplayFields {
            header: w.header,
            body: w.body,
        };
        let input = match (fields.header.kind, fields.body.predicate()) {
            (NORMAL, 0) => PublicInput::Normal {
                parsed: decode_input(&w.tail)?,
                raw: w.tail,
            },
            (NO_REVEAL, 0) if w.tail.is_empty() => PublicInput::NoReveal,
            (INVALID_PAYLOAD, _) => PublicInput::Invalid(
                Commitments::from_ssz_bytes(&w.tail)
                    .map_err(|_| anyhow::anyhow!("invalid commitment list"))?,
            ),
            _ => anyhow::bail!("result differs from key reveal authentication schema"),
        };
        let public = Self { fields, input };
        public.check_shape()?;
        Ok(public)
    }

    fn check_shape(&self) -> anyhow::Result<()> {
        use ssz::Encode;
        let fault = self.body.key_reveal_fault()?;
        if let PublicInput::Invalid(list) = &self.input {
            let a = self
                .body
                .auction()
                .ok_or_else(|| anyhow::anyhow!("missing auction"))?;
            invalid_extent(
                a.predicate,
                fault,
                a.descriptor.original_length,
                list.ssz_bytes_len(),
                MIN_TRANSACTIONS,
            )?;
        }
        Ok(())
    }

    // The last SSZ offset depends only on the header and body. Encode the
    // bounded prefix with an empty dynamic tail and borrow the NORMAL bytes.
    pub(crate) fn encoded_parts(&self) -> (Vec<u8>, &[u8]) {
        use ssz::Encode;
        match &self.input {
            PublicInput::Normal { raw, .. } => {
                let prefix = ReplayView {
                    tail: &PublicInput::NoReveal,
                    ..self.view()
                };
                (prefix.as_ssz_bytes(), raw)
            }
            _ => (self.as_ssz_bytes(), &[]),
        }
    }

    pub fn matches_ssz(&self, raw: &[u8]) -> bool {
        let (prefix, tail) = self.encoded_parts();
        raw.strip_prefix(prefix.as_slice()) == Some(tail)
    }

    pub fn append_tail(&self, buf: &mut Vec<u8>) {
        ssz::Encode::ssz_append(&self.input, buf)
    }

    pub fn tail_len(&self) -> usize {
        ssz::Encode::ssz_bytes_len(&self.input)
    }

    pub fn into_native(self, original: Option<CandidateBytes>) -> anyhow::Result<NativeReplay> {
        let invalid_original = match (&self.input, original) {
            (PublicInput::Normal { .. } | PublicInput::NoReveal, None) => None,
            (PublicInput::Invalid(expected), Some(raw)) => {
                let (derived, candidate) = self.fields.open_invalid(&raw)?;
                anyhow::ensure!(
                    &derived == expected,
                    "private candidate differs from public record"
                );
                Some((raw, candidate))
            }
            (PublicInput::Invalid(_), None) => anyhow::bail!("missing invalid candidate"),
            _ => anyhow::bail!("unexpected invalid candidate"),
        };
        Ok(NativeReplay {
            public: self,
            invalid_original,
        })
    }
}

fn decode_input(raw: &[u8]) -> anyhow::Result<Input> {
    use ssz::{Decode, Encode};
    let input =
        Input::from_ssz_bytes(raw).map_err(|_| anyhow::anyhow!("invalid candidate input"))?;
    anyhow::ensure!(input.as_ssz_bytes() == raw, "noncanonical candidate");
    Ok(input)
}

impl ReplayFields {
    fn open_invalid(&self, raw: &[u8]) -> anyhow::Result<(Commitments, Option<Input>)> {
        use crate::key_reveal::KeyRevealFaultStage;
        use anyhow::{Context, ensure};
        let a = self.body.auction().context("missing auction")?;
        ensure!(
            !raw.is_empty() && a.descriptor == ObjectDescriptor::candidate(raw),
            "unattributable reveal bytes"
        );
        if a.predicate == INVALID_CANDIDATE_SSZ {
            ensure!(
                decode_input(raw).is_err(),
                "candidate encoding contradicts signed result"
            );
            return Ok((Commitments::default(), None));
        }
        let input = decode_input(raw)?;
        let count = if let Some(fault) = self.body.key_reveal_fault()? {
            let index = usize::from(fault.index);
            ensure!(
                !input.key_reveals.is_empty(),
                "key reveal penalty lacks an invalid reveal"
            );
            ensure!(
                index < input.key_reveals.len(),
                "invalid key reveal fault locator"
            );
            index + usize::from(fault.stage >= KeyRevealFaultStage::PublicKey as u8)
        } else if a.predicate == INVALID_TRANSACTION_COUNT {
            0
        } else {
            input.key_reveals.len()
        };
        let list = Commitments::new(input.key_reveals[..count].to_vec())
            .map_err(|_| anyhow::anyhow!("invalid commitment count"))?;
        Ok((list, Some(input)))
    }
}

impl NativeReplay {
    pub fn public(&self) -> &PublicReplay {
        &self.public
    }
    pub fn into_public(self) -> PublicReplay {
        self.public
    }
    pub fn candidate(&self) -> Option<&Input> {
        match &self.public.input {
            PublicInput::Normal { parsed, .. } => Some(parsed),
            PublicInput::NoReveal => None,
            PublicInput::Invalid(_) => self.invalid_original.as_ref()?.1.as_ref(),
        }
    }
    pub fn original(&self) -> &[u8] {
        match &self.public.input {
            PublicInput::Normal { raw, .. } => raw,
            PublicInput::NoReveal => &[],
            PublicInput::Invalid(_) => {
                &self
                    .invalid_original
                    .as_ref()
                    .expect("opened invalid candidate")
                    .0
            }
        }
    }

    fn from_wire(w: ReplayWire) -> anyhow::Result<Self> {
        if w.header.kind != INVALID_PAYLOAD {
            let p = PublicReplay::from_wire(w)?;
            p.validate_complete()?;
            return p.into_native(None);
        }
        let fields = ReplayFields {
            header: w.header,
            body: w.body,
        };
        let (list, candidate) = fields.open_invalid(&w.tail)?;
        let public = PublicReplay {
            fields,
            input: PublicInput::Invalid(list),
        };
        public.check_shape()?;
        public.validate_complete()?;
        Ok(Self {
            public,
            invalid_original: Some((w.tail, candidate)),
        })
    }
}

impl ssz::Encode for PublicReplay {
    fn is_ssz_fixed_len() -> bool {
        false
    }
    fn ssz_bytes_len(&self) -> usize {
        self.view().ssz_bytes_len()
    }
    fn ssz_append(&self, buf: &mut Vec<u8>) {
        self.view().ssz_append(buf)
    }
}
impl ssz::Encode for NativeReplay {
    fn is_ssz_fixed_len() -> bool {
        false
    }
    fn ssz_bytes_len(&self) -> usize {
        self.public.ssz_bytes_len() - self.public.tail_len() + self.original().len()
    }
    fn ssz_append(&self, buf: &mut Vec<u8>) {
        if let Some((tail, _)) = self.invalid_original.as_ref() {
            ReplayView {
                header: &self.header,
                body: &self.body,
                tail,
            }
            .ssz_append(buf);
        } else {
            self.public.ssz_append(buf)
        }
    }
}
impl ssz::Decode for PublicReplay {
    fn is_ssz_fixed_len() -> bool {
        false
    }
    fn from_ssz_bytes(raw: &[u8]) -> Result<Self, ssz::DecodeError> {
        if raw.len() > MAX_RECORD_BYTES {
            return Err(ssz::DecodeError::BytesInvalid("oversized replay".into()));
        }
        let p = Self::from_wire(ReplayWire::from_ssz_bytes(raw)?).map_err(invalid_wire)?;
        p.validate_complete().map_err(invalid_wire)?;
        Ok(p)
    }
}
impl ssz::Decode for NativeReplay {
    fn is_ssz_fixed_len() -> bool {
        false
    }
    fn from_ssz_bytes(raw: &[u8]) -> Result<Self, ssz::DecodeError> {
        if raw.len() > MAX_RECORD_BYTES {
            return Err(ssz::DecodeError::BytesInvalid("oversized replay".into()));
        }
        Self::from_wire(ReplayWire::from_ssz_bytes(raw)?).map_err(invalid_wire)
    }
}
fn invalid_wire(e: anyhow::Error) -> ssz::DecodeError {
    ssz::DecodeError::BytesInvalid(e.to_string())
}

/// Derived in one pass from the original candidate and the transmitted fields.
/// Full SSZ inputs use the separate verification path and retain their commitments.
pub struct ReconstructedReplay {
    inputs: PublicReplay,
    roles: Vec<AuthStatement>,
    reveals: Vec<KeyRevealAuthStatement>,
}

impl ReconstructedReplay {
    pub fn inputs(&self) -> &PublicReplay {
        &self.inputs
    }
    pub fn into_inputs(self) -> PublicReplay {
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

impl PublicReplay {
    /// Fill fields omitted by the DA projection. Derive all identities locally;
    /// callers supply only retained fields and the selected schedule.
    pub fn reconstruct(
        header: Header,
        body: ResultBody,
        tail: CandidateBytes,
        schedule: crate::ReplaySchedule<'_>,
    ) -> anyhow::Result<ReconstructedReplay> {
        use anyhow::{Context, ensure};
        use tree_hash::TreeHash;
        let mut row = Self::from_wire(ReplayWire { header, body, tail })?;
        row.verify_scheduled_time(schedule)?;
        row.fields.body.key_reveal_fault()?;
        let tail: &[u8] = match &row.input {
            PublicInput::Normal { raw: bytes, .. } => bytes,
            _ => &[],
        };
        let c = &row.fields.body.context;
        let h = &mut row.fields.header;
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
            (h.kind == INVALID_PAYLOAD || (h.kind == NO_REVEAL) == tail.is_empty())
                && tail.len() as u64 <= c.max_candidate_bytes,
            "invalid delivery length"
        );
        let mut bid_identity = None;
        let payload = match &mut row.fields.body.production {
            Production::Validator(v) => {
                ensure!(h.kind == NORMAL, "validator may only produce NORMAL");
                v.payload = crate::payload::payload_commitment(
                    crate::Hash(c.tree_hash_root().0),
                    ObjectDescriptor::candidate(tail),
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
                if h.kind == NORMAL {
                    a.descriptor = ObjectDescriptor::candidate(tail);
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
        h.body_root = row.fields.body.root();
        let reveals = row.public_reveals_for(payload)?;
        let roles = row.role_inputs(bid_identity);
        Ok(ReconstructedReplay {
            inputs: row,
            roles,
            reveals,
        })
    }

    // PublicReplay has offsets for the body and original input. ResultBody
    // has an offset and a union selector for Production.
    fn framing_bytes() -> usize {
        use ssz::Encode;
        Header::ssz_fixed_len()
            + 2 * ssz::BYTES_PER_LENGTH_OFFSET
            + BuildContext::ssz_fixed_len()
            + ssz::BYTES_PER_LENGTH_OFFSET
            + ssz::BYTES_PER_UNION_SELECTOR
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
}
impl ReplayFields {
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
        let o = &self.body.context;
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
        self.body.key_reveal_fault()?;
        anyhow::ensure!(
            self.body.root() == self.header.body_root,
            "record differs from committed body"
        );
        Ok(())
    }
}
impl PublicReplay {
    fn validate_complete(&self) -> anyhow::Result<()> {
        use anyhow::ensure;
        use tree_hash::TreeHash;
        let c = &self.body.context;
        ensure!(
            (MIN_CANDIDATE_BYTES..=MAX_CANDIDATE_BYTES).contains(&c.max_candidate_bytes)
                && c.height.checked_sub(1) == Some(c.parent.h)
                && self.header.height == c.height
                && self.header.parent_id == c.parent.block_id
                && self.header.network_instance_id == c.network_instance_id
                && self.header.execution_time == c.execution_time,
            "invalid replay context"
        );
        self.verify_body_commitments()?;
        let (binding, descriptor, payload) = match &self.body.production {
            Production::Validator(v) => {
                let PublicInput::Normal { raw: bytes, .. } = &self.input else {
                    anyhow::bail!("validator may only produce NORMAL")
                };
                (
                    crate::Hash(c.tree_hash_root().0),
                    ObjectDescriptor::candidate(bytes),
                    v.payload,
                )
            }
            Production::Auction(a) => {
                let auction = a.open(c).auction_id();
                ensure!(a.bid.auction_id == auction.0, "incorrect auction ID");
                if let PublicInput::Normal { raw: bytes, .. } = &self.input {
                    ensure!(
                        ObjectDescriptor::candidate(bytes) == a.descriptor,
                        "unattributable reveal bytes"
                    );
                }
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
        Ok(())
    }
    fn payload(&self) -> Root {
        match &self.body.production {
            Production::Validator(v) => v.payload,
            Production::Auction(a) => a.bid.payload,
        }
    }
}
impl NativeReplay {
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
}
impl PublicReplay {
    /// The INVALID list already contains exactly the inspected prefix.
    pub fn key_reveal_witness_count(&self) -> usize {
        match &self.input {
            PublicInput::Normal { parsed, .. } => parsed.key_reveals.len(),
            PublicInput::NoReveal => 0,
            PublicInput::Invalid(list) => list.len(),
        }
    }
    pub fn normal_reveal_keys(&self) -> anyhow::Result<impl Iterator<Item = (u16, Root)>> {
        anyhow::ensure!(self.header.kind == NORMAL, "expected NORMAL replay record");
        Ok(self
            .public_reveals()?
            .into_iter()
            .map(|s| (s.algorithm, s.context.key_id)))
    }
    pub(crate) fn public_reveals(&self) -> anyhow::Result<Vec<KeyRevealAuthStatement>> {
        self.public_reveals_for(self.payload())
    }
    fn public_reveals_for(&self, payload: Root) -> anyhow::Result<Vec<KeyRevealAuthStatement>> {
        match &self.input {
            PublicInput::Invalid(list) => self.reveal_inputs(payload, list),
            PublicInput::NoReveal => Ok(Vec::new()),
            PublicInput::Normal { parsed, .. } => self.reveal_inputs(payload, &parsed.key_reveals),
        }
    }
    pub fn auth_roots(&self) -> anyhow::Result<Vec<Root>> {
        use tree_hash::TreeHash;
        let mut roots: Vec<_> = self
            .auth_statements()?
            .iter()
            .map(|s| s.tree_hash_root().0)
            .collect();
        roots.extend(self.public_reveals()?.iter().map(|s| s.tree_hash_root().0));
        Ok(roots)
    }
    pub fn expanded_size(&self) -> anyhow::Result<usize> {
        use ssz::Encode;
        let n = self.ssz_bytes_len();
        if self.header.kind != INVALID_PAYLOAD {
            return Ok(n);
        }
        let d = self
            .body
            .auction()
            .ok_or_else(|| anyhow::anyhow!("missing auction"))?
            .descriptor;
        anyhow::ensure!(
            d.is_candidate(self.body.context.max_candidate_bytes),
            "invalid candidate descriptor"
        );
        Ok(n - self.tail_len() + self.tail_len().max(usize::try_from(d.original_length)?))
    }
    fn reveal_inputs(
        &self,
        payload: Root,
        entries: &Commitments,
    ) -> anyhow::Result<Vec<KeyRevealAuthStatement>> {
        use crate::key_reveal::{KeyRevealFaultStage, KeyRevealOutcome};
        let count = entries.len();
        let mut fault_outcome = KeyRevealOutcome::Valid;
        if let Some(fault) = self.body.key_reveal_fault()? {
            if fault.stage == KeyRevealFaultStage::PublicKey as u8 {
                fault_outcome = KeyRevealOutcome::InvalidPublicKey
            } else if fault.stage == KeyRevealFaultStage::PoP as u8 {
                fault_outcome = KeyRevealOutcome::InvalidPoP
            }
        }
        if count == 0 {
            return Ok(Vec::new());
        }
        let open = &self.body.context;
        let hub = crate::addresses::L2_REQUEST_HUB.into_array();
        Ok(entries[..count]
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
}
impl ReplayFields {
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
        let record = Self::from_ssz_bytes(raw).map_err(|err| match err {
            ssz::DecodeError::BytesInvalid(message) => anyhow!(message),
            _ => anyhow!("invalid record SSZ: {err:?}"),
        })?;
        ensure!(record.as_ssz_bytes() == raw, "noncanonical record");
        ensure!(
            record.signatures.len() == record.signature_count()
                && record.signer_keys.len() == record.signature_count(),
            "incorrect role witness count"
        );
        Ok(record)
    }

    pub fn native(&self) -> &NativeReplay {
        &self.replay
    }
    pub fn into_native(self) -> NativeReplay {
        self.replay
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
        self.native().authenticate_signed(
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

impl NativeReplay {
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
    ) -> anyhow::Result<Option<&'a crate::KeyRecord>> {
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

        if h.kind == NORMAL {
            ensure!(
                parent.e.checked_add(1).is_some(),
                "execution height overflow"
            );
        }
        let Some(body) = self.body.auction() else {
            return Ok(None);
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
        Ok(Some(key))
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
        signed.native().verify_execution_time()?;
        for case in [
            "zero", "early", "parent", "version", "header", "late", "overflow",
        ] {
            let mut input = signed.public().fields.clone();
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
    fn reconstructed_record_limit() {
        let signed =
            ReplayRecord::decode_canonical(include_bytes!("../../../spec/testvectors/normal.ssz"))
                .unwrap();
        let native = || {
            use ssz::Encode;
            let input = Input {
                transactions: VariableList::new(vec![
                    TransactionBytes::new(vec![0; (1 << 20) - 12]).unwrap(),
                ])
                .unwrap(),
                key_reveals: VariableList::default(),
            };
            let bytes = input.as_ssz_bytes();
            assert_eq!(bytes.len(), 1 << 20);
            let replay = PublicReplay::reconstruct(
                signed.header.clone(),
                signed.body.clone(),
                CandidateBytes::new(bytes).unwrap(),
                crate::ReplaySchedule::client(signed.header.network_instance_id.into()),
            )
            .unwrap()
            .inputs;
            replay.into_native(None).unwrap()
        };
        let signature = Signature::new(vec![0; crate::MAX_NATIVE_SIGNATURE_BYTES]).unwrap();
        let signatures = vec![signature; MAX_REPLAY_SIGNATURE_COUNT];
        assert!(
            native()
                .with_witnesses(
                    &signatures,
                    signed.signer_keys.clone(),
                    VariableList::default()
                )
                .is_ok()
        );
        assert!(
            native()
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
            native()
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
