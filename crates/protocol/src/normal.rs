//! Canonical replay containers for the development consensus profile.
use crate::{DecisionRecovery, payload::ObjectDescriptor};
use ssz_derive::{Decode, Encode};
use ssz_types::{
    VariableList,
    typenum::{U16, U1024, U1048576},
};
use tree_hash_derive::TreeHash;

type Root = [u8; 32];
pub const INVALID_CANDIDATE_SSZ: u8 = 1;
pub const INVALID_EXECUTION_HASH: u8 = 2;
pub const INVALID_KEY_REVEAL: u8 = 3;

pub use crate::signature::Signature;
pub(crate) const BASE_REPLAY_SIGNATURE_COUNT: usize = 2;
pub const MAX_RECORD_BYTES: usize = 2 << 20;
pub type OriginalBytes = VariableList<u8, U1048576>;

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
    pub instance: Root,
    pub protocol_profile: Root,
    pub execution_profile: Root,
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
    pub height_context: Root,
    pub max_candidate_bytes: u64,
}
#[derive(Clone, Debug, Decode, Encode, TreeHash)]
pub struct KeyReveal {
    pub sequence: u64,
    pub algorithm: u16,
    pub public_key: VariableList<u8, ssz_types::typenum::U8192>,
    pub proof: VariableList<u8, ssz_types::typenum::U65536>,
}
#[derive(Debug, Decode, Encode, TreeHash)]
pub struct Input {
    pub coinbase: [u8; 20],
    pub random: Root,
    pub bid_gwei: u64,
    pub transactions: VariableList<OriginalBytes, U1024>,
    pub key_reveals: VariableList<KeyReveal, U16>,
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
#[derive(Debug, Decode, Encode, TreeHash)]
pub struct Body {
    pub open_root: Root,
    pub selection_root: Root,
    pub payload: Root,
    pub execution_hash: Root,
    pub da_gas_price: u64,
    pub predicate: u8,
    pub recovery: DecisionRecovery,
}
#[derive(Clone, Debug, Decode, Encode, TreeHash)]
pub struct Header {
    pub network_id: Root,
    pub kind: u8,
    pub height: u64,
    pub time: u64,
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
#[derive(Debug, Decode, Encode, TreeHash)]
pub struct ReplayRecord {
    pub open: Open,
    pub winner: SignedBid,
    pub selection: Selection,
    pub original_input: OriginalBytes,
    pub body: Body,
    pub header: Header,
    pub signature: Signature,
}

#[derive(Debug, Decode, Encode)]
pub struct UnsignedBody {
    open_root: Root,
    selection_root: Root,
    payload: Root,
    execution_hash: Root,
    pub da_gas_price: u64,
    pub predicate: u8,
    decision_recovery_round: u64,
    actual_recovery_notice: Option<crate::RecoveryNotice>,
}

impl UnsignedBody {
    pub fn root(&self) -> tree_hash::Hash256 {
        use tree_hash::TreeHash;
        let (value, selector) = self
            .actual_recovery_notice
            .as_ref()
            .map_or((tree_hash::Hash256::ZERO, 0), |n| (n.tree_hash_root(), 1));
        let notice =
            tree_hash::mix_in_selector(&value, selector).expect("optional notice selector");
        let fields = [
            self.open_root,
            self.selection_root,
            self.payload,
            self.execution_hash,
            self.da_gas_price.tree_hash_root().0,
            self.predicate.tree_hash_root().0,
            self.decision_recovery_round.tree_hash_root().0,
            notice.0,
        ];
        tree_hash::merkle_root(fields.as_flattened(), fields.len())
    }
}

impl Body {
    pub fn unsigned(&self) -> UnsignedBody {
        UnsignedBody {
            open_root: self.open_root,
            selection_root: self.selection_root,
            payload: self.payload,
            execution_hash: self.execution_hash,
            da_gas_price: self.da_gas_price,
            predicate: self.predicate,
            decision_recovery_round: self.recovery.decision_recovery_round(),
            actual_recovery_notice: self
                .recovery
                .actual_recovery_notice()
                .map(|n| n.notice().clone()),
        }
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
    pub original_input: OriginalBytes,
    pub body: UnsignedBody,
    pub header: Header,
}

pub struct ReplayIdentity {
    pub instance: Root,
    pub protocol_profile: Root,
    pub execution_profile: Root,
}

#[derive(TreeHash)]
pub(crate) struct AuthStatement {
    instance: Root,
    profile: Root,
    height: u64,
    parent_id: Root,
    parent_root: Root,
    attempt: u64,
    recovery_round: u64,
    purpose: u8,
    entity: u64,
    pub(crate) key_id: Root,
    object_id: Root,
    pub(crate) digest: Root,
}

impl ReplayInputs {
    pub fn verify_body_commitments(&self) -> anyhow::Result<()> {
        use anyhow::ensure;
        use tree_hash::TreeHash;
        ensure!(
            self.open.tree_hash_root().0 == self.body.open_root
                && self.selection.id() == self.body.selection_root
                && self.body.root().0 == self.header.body_root,
            "record differs from committed Open, Selection or body"
        );
        Ok(())
    }

    /// Attach the original signatures in obligation order for historical STF verification.
    pub fn with_signatures(self, signatures: &[Signature]) -> anyhow::Result<ReplayRecord> {
        use anyhow::{anyhow, ensure};
        let body = self.body;
        let count =
            BASE_REPLAY_SIGNATURE_COUNT + usize::from(body.actual_recovery_notice.is_some());
        ensure!(signatures.len() == count, "incomplete raw signatures");
        let notice = body
            .actual_recovery_notice
            .map(|notice| crate::SignedRecoveryNotice::new(notice, signatures[count - 2].clone()));
        let recovery = DecisionRecovery::new(body.decision_recovery_round, notice)
            .map_err(|err| anyhow!("invalid decision recovery: {err:?}"))?;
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
            body: Body {
                open_root: body.open_root,
                selection_root: body.selection_root,
                payload: body.payload,
                execution_hash: body.execution_hash,
                da_gas_price: body.da_gas_price,
                predicate: body.predicate,
                recovery,
            },
            header: self.header,
            signature: signatures[count - 1].clone(),
        };
        ensure!(
            record.ssz_bytes_len() <= MAX_RECORD_BYTES,
            "oversized reconstructed record"
        );
        Ok(record)
    }

    pub fn auth_roots(&self, domain: crate::BlockIDDomain) -> anyhow::Result<Vec<Root>> {
        use tree_hash::TreeHash;
        Ok(self
            .auth_statements(domain)?
            .iter()
            .map(|statement| statement.tree_hash_root().0)
            .collect())
    }

    pub(crate) fn auth_statements(
        &self,
        domain: crate::BlockIDDomain,
    ) -> anyhow::Result<Vec<AuthStatement>> {
        use crate::{BlockSigningDomain, Hash, HeaderRoot, derive_block_id, derive_sign_digest};
        use tree_hash::TreeHash;
        let o = &self.open;
        let mut statements = Vec::with_capacity(BASE_REPLAY_SIGNATURE_COUNT + 1);
        let mut add = |purpose, tag: &[u8], entity, key_id, object_id, root, round| {
            let digest = derive_sign_digest(
                HeaderRoot(Hash(root)),
                BlockSigningDomain(Hash(crate::payload::domain(tag))),
            )
            .0
            .0;
            statements.push(AuthStatement {
                instance: o.instance,
                profile: o.protocol_profile,
                height: o.height,
                parent_id: o.parent.block_id,
                parent_root: o.parent.consensus_root,
                attempt: o.attempt,
                recovery_round: round,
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
            2,
            b"METIS_BID_SIGN",
            bid.sequencer_index,
            bid.sequencer_key_id,
            bid.id(),
            bid.tree_hash_root().0,
            0,
        );
        let round = self.body.decision_recovery_round;
        match &self.body.actual_recovery_notice {
            None => anyhow::ensure!(round == 0, "missing recovery notice"),
            Some(n) => {
                anyhow::ensure!(
                    round > 0 && round == n.recovery_round,
                    "invalid recovery round"
                );
                let id = n
                    .id(crate::RecoveryNoticeIDDomain(Hash(crate::payload::domain(
                        b"METIS_RECOVERY_NOTICE_ID",
                    ))))
                    .0
                    .0;
                add(
                    5,
                    b"METIS_RECOVERY_NOTICE_SIGN",
                    0,
                    key,
                    id,
                    n.tree_hash_root().0,
                    round,
                );
            }
        }
        let header = self.header.tree_hash_root().0;
        add(
            4,
            b"METIS_BLOCK_SIGN",
            0,
            key,
            derive_block_id(HeaderRoot(Hash(header)), domain).0.0,
            header,
            round,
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
            body: self.body.unsigned(),
            header: self.header.clone(),
        }
    }

    pub fn head(&self, e: u64, execution_root: Root) -> Head {
        self.header.head(e, execution_root)
    }

    pub fn signatures(&self) -> Vec<&[u8]> {
        let mut signatures: Vec<&[u8]> = vec![&self.winner.signature];
        if let Some(notice) = self.body.recovery.actual_recovery_notice() {
            signatures.push(notice.original_height_validator_signature());
        }
        signatures.push(&self.signature);
        signatures
    }

    /// Authenticate the signed result and the original input it commits.
    pub fn authenticate_result<'a>(
        &self,
        parent: &Head,
        instance: Root,
        protocol: Root,
        execution: Root,
        validator: &crate::KeyRecord,
        bidder: impl Fn(&Bid) -> anyhow::Result<&'a crate::KeyRecord>,
    ) -> anyhow::Result<()> {
        self.replay_inputs().authenticate_signed(
            parent,
            ReplayIdentity {
                instance,
                protocol_profile: protocol,
                execution_profile: execution,
            },
            validator,
            bidder,
            &self.signatures(),
        )
    }
}

impl Header {
    pub fn head(&self, e: u64, execution_root: Root) -> Head {
        use crate::{BlockIDDomain, Hash, HeaderRoot, derive_block_id};
        use tree_hash::TreeHash;
        let h = self;
        Head {
            h: h.height,
            e,
            time: h.time,
            block_id: derive_block_id(
                HeaderRoot(Hash(h.tree_hash_root().0)),
                BlockIDDomain(Hash(crate::payload::domain(b"METIS_BLOCK_ID"))),
            )
            .0
            .0,
            consensus_root: h.consensus_root,
            execution_hash: h.execution_hash,
            execution_root,
        }
    }
}

impl ReplayInputs {
    /// Check the native signatures in Bid, optional RecoveryNotice and Result order
    /// using the keys derived independently from the historical parent.
    pub fn authenticate_signed<'a>(
        &self,
        parent: &Head,
        identity: ReplayIdentity,
        validator: &crate::KeyRecord,
        bidder: impl Fn(&Bid) -> anyhow::Result<&'a crate::KeyRecord>,
        signatures: &[&[u8]],
    ) -> anyhow::Result<()> {
        use anyhow::ensure;
        let policy = crate::SignaturePolicy::for_profile(identity.protocol_profile)?;
        let key = self.authenticate_roles(parent, identity, validator, bidder)?;
        let statements = self.auth_statements(crate::BlockIDDomain(crate::Hash(
            crate::payload::domain(b"METIS_BLOCK_ID"),
        )))?;
        ensure!(
            signatures.len() == statements.len(),
            "incomplete raw signatures"
        );
        for (i, (statement, signature)) in statements.iter().zip(signatures).enumerate() {
            let signer = if i == 0 { key } else { validator };
            ensure!(
                policy.verify(signer, &statement.digest, signature),
                "invalid native signature"
            );
        }
        Ok(())
    }

    /// Check structure and historical role bindings before deriving State obligations.
    /// The caller supplies the authenticated common parent, native roles and scheduled profiles.
    pub fn authenticate_roles<'a>(
        &self,
        parent: &Head,
        ReplayIdentity {
            instance,
            protocol_profile: protocol,
            execution_profile: execution,
        }: ReplayIdentity,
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
        ensure!(
            h.network_id == instance
                && self.open.instance == instance
                && self.open.protocol_profile == protocol
                && self.open.execution_profile == execution,
            "signed instance or profile mismatch"
        );
        let o = &self.open;
        ensure!(
            validator.id(instance) == o.validator_key_id,
            "validator KeyID differs from parent binding"
        );
        let context = crate::keccak256(
            &[
                &crate::payload::domain(b"METIS_HEIGHT_CONTEXT")[..],
                &ssz::Encode::as_ssz_bytes(parent),
                &protocol,
                &execution,
            ]
            .concat(),
        );
        ensure!(
            o.height_context == context.0
                && o.attempt > 0
                && o.open_time >= parent.time
                && o.open_time.checked_add(8).is_some()
                && o.open_time.checked_add(2) == Some(o.bid_deadline)
                && o.bid_deadline.checked_add(1) == Some(o.selection_deadline)
                && o.reveal_window == 2
                && o.pacing == 1
                && o.max_candidate_bytes == 1 << 20,
            "invalid frozen Open context"
        );
        let body = &self.body;
        ensure!(
            h.body_root == body.root().0 && h.execution_hash == body.execution_hash,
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
            key.id(instance) == bid.sequencer_key_id,
            "bid KeyID differs from parent binding"
        );
        let selection_id = self.selection.id();
        ensure!(
            body.selection_root == selection_id && self.selection.winning_bid == bid.id(),
            "signed selection mismatch"
        );
        let mut start = self.selection.signed_time;
        let mut end = self.selection.reveal_deadline;
        ensure!(
            (self.open.bid_deadline..=self.open.selection_deadline).contains(&start)
                && start.checked_add(self.open.reveal_window) == Some(end),
            "invalid selection window"
        );
        if let Some(n) = &body.actual_recovery_notice {
            ensure!(
                body.decision_recovery_round > 0
                    && n.recovery_round == body.decision_recovery_round,
                "invalid recovery round"
            );
            let params = crate::keccak256(
                &[
                    &crate::payload::domain(b"METIS_RECOVERY_PARAMETERS")[..],
                    &1u64.to_le_bytes(),
                    &self.open.reveal_window.to_le_bytes(),
                ]
                .concat(),
            );
            ensure!(
                n.network_instance_id == instance
                    && n.h == height
                    && n.parent_consensus_block_id == parent.block_id
                    && n.auction_id == auction.0
                    && n.selection_id == selection_id
                    && n.source_protocol_profile_id == protocol
                    && n.frozen_recovery_parameters_id == params.0
                    && n.reason_code == 1,
                "notice differs from selected context"
            );
            ensure!(
                n.notice_time >= start
                    && n.notice_time.checked_add(1) == Some(n.window_start)
                    && n.window_start.checked_add(self.open.reveal_window)
                        == Some(n.reveal_deadline),
                "invalid recovery window"
            );
            start = n.window_start;
            end = n.reveal_deadline;
        } else {
            ensure!(body.decision_recovery_round == 0, "missing recovery notice");
        }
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
                        | (3, INVALID_EXECUTION_HASH | INVALID_KEY_REVEAL, true)
                ),
                "candidate encoding contradicts signed result"
            );
        }
        Ok(key)
    }
}

#[cfg(test)]
mod key_reveal_tests {
    use super::*;
    use ssz::{Decode, Encode};

    #[test]
    fn variable_key_reveal_wire() {
        let vector: serde_json::Value =
            serde_json::from_str(include_str!("../../../spec/state/key-reveal.json")).unwrap();
        let wire =
            alloy_primitives::hex::decode(vector["wireOnlyExample"]["ssz"].as_str().unwrap())
                .unwrap();
        let id = &vector["keyIDExample"];
        let hex = |field: &str| alloy_primitives::hex::decode(id[field].as_str().unwrap()).unwrap();
        assert_eq!(
            crate::consensus_key_id(
                hex("network").try_into().unwrap(),
                id["algorithm"].as_u64().unwrap().try_into().unwrap(),
                &hex("key")
            )
            .as_slice(),
            hex("id")
        );
        let list = VariableList::<KeyReveal, U16>::from_ssz_bytes(&wire).unwrap();
        assert_eq!(list.as_ssz_bytes(), wire);
        assert_eq!(&list[0].public_key[..], &[0xaa, 0xbb]);
        assert_eq!(&list[1].proof[..], &[0xee, 0xff]);
        for (key, proof) in [(17u32, 20u32), (19, 20), (18, 17), (18, 22)] {
            let mut item = wire[8..29].to_vec();
            item[10..14].copy_from_slice(&key.to_le_bytes());
            item[14..18].copy_from_slice(&proof.to_le_bytes());
            assert!(KeyReveal::from_ssz_bytes(&item).is_err());
        }
        for (key_len, proof_len, valid) in [
            (8192usize, 65536usize, true),
            (8193, 1, false),
            (1, 65537, false),
        ] {
            let mut bytes = vec![0; 18 + key_len + proof_len];
            bytes[10..14].copy_from_slice(&18u32.to_le_bytes());
            bytes[14..18].copy_from_slice(&((18 + key_len) as u32).to_le_bytes());
            assert_eq!(KeyReveal::from_ssz_bytes(&bytes).is_ok(), valid);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reconstructed_record_limit() {
        let mut signed =
            ReplayRecord::decode_canonical(include_bytes!("../../../spec/testvectors/normal.ssz"))
                .unwrap();
        signed.original_input = VariableList::new(vec![0; 1 << 20]).unwrap();
        let signature = Signature::new(vec![0; crate::MAX_NATIVE_SIGNATURE_BYTES]).unwrap();
        let signatures = vec![signature; BASE_REPLAY_SIGNATURE_COUNT];
        assert!(signed.replay_inputs().with_signatures(&signatures).is_ok());
        assert!(
            signed
                .replay_inputs()
                .with_signatures(&signatures[..1])
                .is_err()
        );
        let mut extra = signatures.clone();
        extra.push(signatures[0].clone());
        assert!(signed.replay_inputs().with_signatures(&extra).is_err());
        assert_eq!(
            ReplayRecord::decode_canonical(&vec![0; MAX_RECORD_BYTES + 1])
                .unwrap_err()
                .to_string(),
            "oversized record"
        );
    }
}
