//! Joint replay of a native height with its authenticated state Witnesses.
use crate::{
    ProtocolVersion, Schedule,
    normal::{Context, ExecutedBlock, ParentExecution, execute_block},
};
use alloy_consensus::Header;
use alloy_eips::eip7685::Requests;
use alloy_primitives::{B256, Bytes, keccak256};
use alloy_rlp::{Encodable, decode_exact, encode};
use anyhow::{Context as _, Result, ensure};
use metis_protocol::ReplaySchedule;
use metis_protocol::l1::history::{HistoryFact, HistoryFacts};
use metis_protocol::normal::{Bid, ReplayIdentity, ReplayInputs, ReplayRecord, WitnessSections};
use metis_protocol::normal::{INVALID_EXECUTION_BLOCK_SIZE, INVALID_EXECUTION_HASH};

/// Network inputs come from the authenticated genesis. Source inputs must come
/// from the parent's authenticated History Facts and L1Origin cursor.
pub struct ReplayContext<'a> {
    pub outbox_domain: Option<B256>,
    pub schedule: ReplaySchedule<'a>,
    pub chain_id: u64,
    pub execution_genesis: u64,
    pub publication_plan: B256,
    pub updated_source: Option<[u8; 32]>,
    pub projection: Option<&'a [u8; 192]>,
    pub origin_storage_root: Option<B256>,
    pub da_price: u64,
}

/// Replay a signed result from the common head. The request opening supplied
/// alongside the header is checked against both the header and the Hub call.
pub fn verify(
    parent: &metis_protocol::normal::Head,
    context: ReplayContext<'_>,
    raw_record: &[u8],
    witness: &[u8],
    raw_header: &[u8],
    requests: &[Bytes],
) -> Result<(metis_protocol::normal::Head, Option<super::normal::Public>)> {
    let signed = ReplayRecord::decode_canonical(raw_record)?;
    let replay = ReplayWitness::open(parent, context.schedule, witness)?;
    let (head, block, _) = replay.verify(
        parent,
        context,
        signed.replay_inputs(),
        Some(&signed),
        raw_header,
        requests,
    )?;
    Ok((head, block.map(|b| b.public)))
}

/// Conditional State output. The caller must bind the ordered obligations to
/// the independently verified signatures before accepting this head.
pub struct UnsignedResult {
    pub head: metis_protocol::normal::Head,
    pub block: Option<super::normal::Public>,
    pub auth_roots: Vec<[u8; 32]>,
}

/// Replay DA inputs against a trusted parent and authenticated source context.
pub fn verify_unsigned(
    parent: &metis_protocol::normal::Head,
    context: ReplayContext<'_>,
    input: ReplayInputs,
    witness: &[u8],
    raw_header: &[u8],
    requests: &[Bytes],
) -> Result<UnsignedResult> {
    let replay = ReplayWitness::open(parent, context.schedule, witness)?;
    let (head, block, auth_roots) =
        replay.verify(parent, context, input, None, raw_header, requests)?;
    Ok(UnsignedResult {
        head,
        block: block.map(|b| b.public),
        auth_roots,
    })
}

struct ReplayWitness<'a> {
    sections: WitnessSections<'a>,
    native: metis_protocol::native::NativeParent<'a>,
}

impl<'a> ReplayWitness<'a> {
    fn open(
        parent: &metis_protocol::normal::Head,
        schedule: ReplaySchedule<'a>,
        witness: &'a [u8],
    ) -> Result<Self> {
        let sections = WitnessSections::decode(witness)?;
        ensure!(
            sections.head == encode(parent),
            "Witness common head mismatch"
        );
        let native = metis_protocol::native::NativeParent::open_sections(
            schedule,
            metis_protocol::Hash(parent.consensus_root),
            sections,
        )?;
        Ok(Self { sections, native })
    }
    fn verify(
        self,
        parent: &metis_protocol::normal::Head,
        context: ReplayContext<'a>,
        mut record: ReplayInputs,
        signed: Option<&ReplayRecord>,
        raw_header: &[u8],
        requests: &[Bytes],
    ) -> Result<(
        metis_protocol::normal::Head,
        Option<ExecutedBlock>,
        Vec<[u8; 32]>,
    )> {
        use metis_protocol::{Hash, native::NativeParent, normal::Input};
        use ssz::Decode;
        let Self {
            sections,
            mut native,
        } = self;
        let el = ParentExecution::open(sections.execution, parent.execution_hash.into(), parent.e)?;
        let prev = &el.header;
        ensure!(
            prev.state_root.0 == parent.execution_root,
            "execution parent root mismatch"
        );
        let identity = ReplayIdentity {
            schedule: context.schedule,
            parent_execution_time: prev.timestamp,
        };
        let bidder = |bid: &Bid| native.bidder(bid, record.body.context.open_time);
        let auth = if let Some(signed) = signed {
            record.authenticate_signed(
                parent,
                identity,
                native.validator(),
                bidder,
                &signed.signatures(),
                &signed.signer_keys,
            )?;
            Vec::new()
        } else {
            record.authenticate_roles(parent, identity, native.validator(), bidder)?;
            record.auth_roots()?
        };
        ensure!(
            record.body.context.publication_plan == context.publication_plan.0,
            "signed source context mismatch"
        );
        record.body.context.protocol_version.rules()?;
        let expected_gas = native.execution().next_gas_limit(prev.gas_limit)?;
        let mut head = record.header.head(parent.e, parent.execution_root);
        let hub = metis_protocol::addresses::L2_REQUEST_HUB.into_array();
        let kind = record.header.kind;
        let reveal_witnesses = signed.map(|record| &record.key_reveal_witnesses[..]);
        let witness_count_matches = match reveal_witnesses {
            Some(witnesses) => record
                .key_reveal_witness_count()
                .map(|count| count == witnesses.len()),
            None => Ok(true),
        };
        if kind != 1 {
            ensure!(
                native
                    .apply(&record, reveal_witnesses, &[], hub, None, None)?
                    .root
                    .0
                    == head.consensus_root,
                "CL-only post root mismatch"
            );
            if !matches!(
                record.body.predicate(),
                INVALID_EXECUTION_HASH | INVALID_EXECUTION_BLOCK_SIZE
            ) {
                ensure!(
                    raw_header.is_empty() && requests.is_empty(),
                    "unexpected candidate opening"
                );
                ensure!(witness_count_matches?, "incorrect key reveal witness count");
                return Ok((head, None, auth));
            }
            native = NativeParent::open_sections(
                context.schedule,
                Hash(parent.consensus_root),
                sections,
            )?;
            // Execute the attributed proposal as NORMAL; only discipline was committed on chain.
            record.header.kind = 1;
        }
        let input = Input::from_ssz_bytes(&record.original_input)
            .map_err(|e| anyhow::anyhow!("input SSZ: {e:?}"))?;
        let h: Header = decode_exact(raw_header)?;
        ensure!(
            h.timestamp == record.body.context.execution_time
                && (kind != 1 || record.header.time >= h.timestamp)
                && Some(h.number) == parent.e.checked_add(1)
                && h.slot_number == Some(record.header.height)
                && h.beneficiary.0.0 == native.producer(&record)?
                && h.mix_hash == B256::ZERO
                && h.parent_beacon_block_root == Some(parent.block_id.into())
                && h.gas_limit == expected_gas
                && h.difficulty.is_zero()
                && h.nonce.is_zero()
                && h.extra_data.is_empty()
                && h.ommers_hash == alloy_consensus::EMPTY_OMMER_ROOT_HASH
                && h.blob_gas_used == Some(0)
                && h.base_fee_per_gas
                    == prev.next_block_base_fee(alloy_eips::eip1559::BaseFeeParams::ethereum()),
            "candidate header environment mismatch"
        );
        ensure!(
            requests.len() <= 3
                && h.requests_hash
                    == Some(Requests::from_requests(requests.iter().cloned()).requests_hash()),
            "request opening mismatch"
        );
        let mut items = vec![];
        let mut checkpoint = None;
        let mut prev = None;
        let key_reveal_bytes = input.key_reveal_request_bytes();
        let mut reveal_family = false;
        for raw in requests {
            let (&ty, data) = raw.split_first().context("empty request family")?;
            ensure!(
                prev.is_none_or(|p| ty > p) && !data.is_empty(),
                "invalid request family order"
            );
            prev = Some(ty);
            match ty {
                metis_protocol::hub::REQUEST_TYPE => {
                    items = metis_protocol::hub::decode_prefix_with(data, |_| context.schedule)?
                }
                metis_protocol::bridge::OUTBOX_REQUEST_TYPE => {
                    checkpoint = metis_protocol::bridge::checkpoint(
                        context.outbox_domain.context("unexpected Outbox")?,
                        data,
                    )?;
                    ensure!(checkpoint.is_some(), "absent Outbox request");
                }
                metis_protocol::hub::KEY_REVEAL_TYPE => {
                    ensure!(data == key_reveal_bytes, "key reveal request mismatch");
                    reveal_family = true;
                }
                _ => anyhow::bail!("unknown request family"),
            }
        }
        ensure!(
            reveal_family == !key_reveal_bytes.is_empty(),
            "missing key reveal request"
        );
        let penalty_gwei = native.penalty_gwei();
        let effects = native.apply(
            &record,
            reveal_witnesses,
            &items,
            hub,
            context.updated_source,
            checkpoint,
        )?;
        ensure!(
            kind != 1 || effects.root.0 == record.header.consensus_root,
            "native post root mismatch"
        );
        ensure!(witness_count_matches?, "incorrect key reveal witness count");
        let txs = input
            .transactions
            .iter()
            .map(|tx| Bytes::copy_from_slice(tx))
            .collect::<Vec<_>>();
        let candidate_hash = keccak256(raw_header);
        let tx_len: usize = txs
            .iter()
            .map(|tx| {
                if tx.first().is_some_and(|b| *b >= 0xc0) {
                    tx.len()
                } else {
                    tx.length()
                }
            })
            .sum();
        let body_len = raw_header.len()
            + alloy_rlp::length_of_length(tx_len)
            + tx_len
            + 1
            + effects.withdrawals.length();
        let oversized = body_len + alloy_rlp::length_of_length(body_len) > 8_388_608;
        ensure!(
            oversized == (record.body.predicate() == INVALID_EXECUTION_BLOCK_SIZE)
                && (oversized
                    || (candidate_hash.0
                        == record
                            .body
                            .auction()
                            .map_or(record.header.execution_hash, |a| a.bid.execution_hash))
                        == (kind == 1)),
            "candidate contradicts signed execution judgment"
        );
        let number = h.number;
        let result = execute_block(
            Context {
                schedule: context.schedule,
                outbox_domain: context.outbox_domain,
                parent_hash: parent.execution_hash.into(),
                execution_hash: candidate_hash,
                chain_id: context.chain_id,
                execution_genesis: context.execution_genesis,
                da_price: context.da_price,
                penalty_gwei,
                projection: context.projection,
                origin_storage_root: context.origin_storage_root,
                withdrawals: &effects.withdrawals,
                rewards: effects.rewards,
                consumed: effects.consumed,
                identities: &effects.identities,
                deposit_outcomes: &effects.deposit_outcomes,
                key_reveal_fees: &effects.key_reveal_fees,
                key_reveal_bytes: &key_reveal_bytes,
            },
            h,
            &txs,
            el,
        )?;
        if kind == 1 {
            head.e = number;
            head.execution_root = result.public.post_root.0;
        }
        Ok((head, (kind == 1).then_some(result), auth))
    }
}

/// Identity fields from the operator-selected Genesis manifest.
#[derive(Clone, Copy, serde::Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct GenesisIdentity {
    pub instance: B256,
    #[serde(rename = "ChainID")]
    pub chain_id: u64,
    pub protocol_version: ProtocolVersion,
}

/// Source and common-head cursor for sequential replay from an approved Genesis.
pub struct RangeReplay {
    outbox_domain: Option<B256>,
    outbox: Option<metis_protocol::bridge::Checkpoint>,
    head: metis_protocol::normal::Head,
    instance: B256,
    chain_id: u64,
    execution_genesis: u64,
    authority: serde_json::Value,
    published: metis_protocol::l1::Anchor,
    history_facts: HistoryFacts,
    pending: Option<metis_protocol::l1::Anchor>,
    applied: [u8; 32],
    origin_storage_root: Option<B256>,
    published_auth_version: [u8; 32],
    ethereum_genesis: B256,
}

impl RangeReplay {
    pub fn from_genesis(
        head: metis_protocol::normal::Head,
        identity: GenesisIdentity,
        outbox_domain: Option<B256>,
        authority: serde_json::Value,
        evidence: &serde_json::Value,
    ) -> Result<Self> {
        Schedule::for_genesis(
            identity.instance,
            head.block_id.into(),
            identity.protocol_version,
            head.time,
        )?;
        Self::open_genesis(head, identity, outbox_domain, authority, evidence)
    }

    /// The Guest obtains the Genesis BlockID independently from its approved
    /// parent context and verifies the Witness prefix against journal word
    /// four. This path requires no compiled network activation dates.
    pub fn from_witness_genesis(
        schedule: ReplaySchedule<'_>,
        expected_block: B256,
        head: metis_protocol::normal::Head,
        identity: GenesisIdentity,
        outbox_domain: Option<B256>,
        authority: serde_json::Value,
        evidence: &serde_json::Value,
    ) -> Result<Self> {
        ensure!(
            schedule.network() == identity.instance
                && expected_block.0 == head.block_id
                && schedule.plan().initial_version() == identity.protocol_version
                && schedule.plan().version_at(head.time) == identity.protocol_version,
            "unexpected Genesis identity or schedule"
        );
        Self::open_genesis(head, identity, outbox_domain, authority, evidence)
    }

    fn open_genesis(
        head: metis_protocol::normal::Head,
        identity: GenesisIdentity,
        outbox_domain: Option<B256>,
        authority: serde_json::Value,
        evidence: &serde_json::Value,
    ) -> Result<Self> {
        let published = metis_protocol::l1::authenticate(&authority, evidence)?;
        ensure!(
            head.h == 0
                && head.time == published.time
                && identity.instance != B256::ZERO
                && identity.chain_id != 0,
            "invalid Genesis cursor"
        );
        use metis_protocol::execution_config::GenesisHeader;
        let rules = identity.protocol_version.rules()?;
        let header = GenesisHeader {
            network_instance_id: identity.instance.0,
            protocol_version: identity.protocol_version,
            h: head.h,
            e: head.e,
            chain_id: identity.chain_id,
            consensus_state_root: head.consensus_root,
            execution_block_hash: head.execution_hash,
            execution_config_root: rules.execution_config.root(),
        };
        let block = header.block_id();
        ensure!(block.0.0 == head.block_id, "invalid Genesis BlockID");
        let version = rules.auth_version.0;
        let applied = published.value_root(&authority, version)?;
        let ethereum_genesis = serde_json::from_value(authority["genesis"].clone())?;
        Ok(Self {
            execution_genesis: head.e,
            outbox_domain,
            outbox: None,
            head,
            instance: identity.instance,
            chain_id: identity.chain_id,
            authority,
            published,
            history_facts: HistoryFacts::default(),
            pending: None,
            applied,
            origin_storage_root: None,
            published_auth_version: version,
            ethereum_genesis,
        })
    }
    /// Drain at each State proof boundary. The next replayed record
    /// contributes its own inherited parent, even without a new UPDATE.
    pub fn take_history_facts(&mut self) -> HistoryFacts {
        std::mem::take(&mut self.history_facts)
    }

    pub fn outbox(&self) -> Option<metis_protocol::bridge::Checkpoint> {
        self.outbox
    }
    pub fn head(&self) -> &metis_protocol::normal::Head {
        &self.head
    }

    /// A new publication requires a verified successor. A retry may reuse the
    /// last authenticated proposal while its parent remains published.
    pub fn advance(
        &mut self,
        raw: &[u8],
        witness: &[u8],
        header: &[u8],
        requests: &[Bytes],
        history: Option<&serde_json::Value>,
    ) -> Result<Option<super::normal::Public>> {
        let signed = ReplayRecord::decode_canonical(raw)?;
        let (public, _) = self.advance_inputs(
            ReplaySchedule::client(self.instance),
            signed.replay_inputs(),
            Some(&signed),
            witness,
            header,
            requests,
            history,
        )?;
        Ok(public)
    }

    /// Replay the unsigned State relation and return its historical role
    /// obligation roots in canonical order. Aggregation must bind their fold
    /// to the DA and independently verified Signature journals.
    pub fn advance_unsigned(
        &mut self,
        schedule: ReplaySchedule<'_>,
        input: ReplayInputs,
        witness: &[u8],
        header: &[u8],
        requests: &[Bytes],
        history: Option<&serde_json::Value>,
    ) -> Result<(Option<super::normal::Public>, Vec<[u8; 32]>)> {
        self.advance_inputs(schedule, input, None, witness, header, requests, history)
    }

    #[allow(clippy::too_many_arguments)]
    fn advance_inputs(
        &mut self,
        schedule: ReplaySchedule<'_>,
        input: ReplayInputs,
        signed: Option<&ReplayRecord>,
        witness: &[u8],
        header: &[u8],
        requests: &[Bytes],
        history: Option<&serde_json::Value>,
    ) -> Result<(Option<super::normal::Public>, Vec<[u8; 32]>)> {
        ensure!(
            schedule.network() == self.instance,
            "unexpected replay schedule network"
        );
        let replay = ReplayWitness::open(&self.head, schedule, witness)?;
        let da_price = replay.native.price(&self.published);
        let parent = self
            .published
            .value_root(&self.authority, self.published_auth_version)?;
        let new = history
            .map(|h| metis_protocol::l1::successor(&self.authority, &self.published, h))
            .transpose()?;
        let plan = input.body.context.publication_plan;
        // A cached successor authenticates Ethereum facts. Its L2 identity
        // belongs to the actual attempt that publishes those facts.
        let update_auth_version = schedule
            .open_rules(input.body.context.execution_time)?
            .auth_version
            .0;
        let update = if new.is_some() || plan != parent {
            let successor = new
                .as_ref()
                .or(self.pending.as_ref())
                .context("missing authenticated publication")?;
            ensure!(
                successor.value_root(&self.authority, update_auth_version)? == plan,
                "publication root mismatch"
            );
            Some(HistoryFact::from(successor))
        } else {
            None
        };
        let mut projection = [0u8; 192];
        projection[24..32].copy_from_slice(&self.published.number.to_be_bytes());
        projection[56..64].copy_from_slice(&self.published.time.to_be_bytes());
        for (word, value) in projection[64..].as_chunks_mut::<32>().0.iter_mut().zip([
            self.published.execution,
            self.published.state,
            self.ethereum_genesis.0,
            self.published_auth_version,
        ]) {
            word.copy_from_slice(&value);
        }
        let (head, output, auth) = replay.verify(
            &self.head,
            ReplayContext {
                outbox_domain: self.outbox_domain,
                schedule,
                chain_id: self.chain_id,
                execution_genesis: self.execution_genesis,
                publication_plan: plan.into(),
                updated_source: (parent != plan).then_some(plan),
                projection: (self.applied != parent).then_some(&projection),
                origin_storage_root: self.origin_storage_root,
                da_price,
            },
            input,
            signed,
            header,
            requests,
        )?;
        // The publication plan was consumed even for a CL-only outcome.
        // Record it before a successful NORMAL can replace the parent.
        self.history_facts
            .insert(HistoryFact::from(&self.published))?;
        if let Some(fact) = update {
            self.history_facts.insert(fact)?;
        }
        if let Some(next) = new {
            self.pending = Some(next);
        }
        if let Some(block) = &output {
            self.outbox = block.outbox;
            self.origin_storage_root = Some(block.origin_storage_root);
            self.applied = parent;
            if plan != parent {
                self.published = self.pending.take().context("missing verified successor")?;
                self.published_auth_version = update_auth_version;
            }
        }
        self.head = head;
        Ok((output.map(|b| b.public), auth))
    }
}
