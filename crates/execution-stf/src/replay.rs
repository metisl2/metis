//! Joint replay of a native height with its authenticated state Witnesses.
use crate::{
    ProtocolVersion, Schedule,
    normal::{Context, ExecutedBlock, ParentExecution, execute_block},
};
use alloy_consensus::Header;
use alloy_eips::eip7685::Requests;
use alloy_primitives::{B256, Bytes, U256, keccak256};
use alloy_rlp::{Encodable, decode_exact, encode};
use anyhow::{Context as _, Result, ensure};
use metis_protocol::ReplaySchedule;
use metis_protocol::l1::history::{HistoryFact, HistoryFacts};
use metis_protocol::l1::{Anchor, Authority, Finality};
use metis_protocol::normal::{Bid, ReplayIdentity, ReplayInputs, ReplayRecord, WitnessSections};
use metis_protocol::normal::{
    INVALID_EXECUTION_BLOCK_SIZE, INVALID_EXECUTION_HASH, INVALID_TRANSACTION, NORMAL,
};
use metis_protocol::{Hash, NetworkInstanceID};
use ssz::Decode;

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
    /// Parent anchor authenticated by the source history, before any UPDATE.
    pub published: &'a Anchor,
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
    let result = replay.verify(
        parent,
        context,
        signed.replay_inputs(),
        Some(&signed),
        raw_header,
        requests,
    )?;
    Ok((result.head, result.block.map(|b| b.public)))
}

/// Diagnostic derived locally. The protocol commits only the predicate.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct TransactionFailure {
    pub index: usize,
    pub reason: &'static str,
}

/// Conditional State output. The caller must bind the ordered obligations to
/// the independently verified signatures before accepting this head.
#[derive(Debug)]
pub struct UnsignedResult {
    pub head: metis_protocol::normal::Head,
    pub block: Option<super::normal::Public>,
    pub auth_roots: Vec<[u8; 32]>,
    /// Local diagnostic excluded from the State, Replay and Signature commitments.
    pub transaction_failure: Option<TransactionFailure>,
}

struct VerifiedHeight {
    head: metis_protocol::normal::Head,
    block: Option<ExecutedBlock>,
    auth_roots: Vec<[u8; 32]>,
    transaction_failure: Option<TransactionFailure>,
}

impl VerifiedHeight {
    fn into_unsigned(self) -> UnsignedResult {
        UnsignedResult {
            head: self.head,
            block: self.block.map(|b| b.public),
            auth_roots: self.auth_roots,
            transaction_failure: self.transaction_failure,
        }
    }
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
    Ok(replay
        .verify(parent, context, input, None, raw_header, requests)?
        .into_unsigned())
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
    ) -> Result<VerifiedHeight> {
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
        let da_price = native.price(context.published);
        ensure!(
            record.body.da_gas_price == da_price,
            "result DA gas price differs from authenticated parent"
        );
        record.body.context.protocol_version.rules()?;
        let expected_gas = native.execution().next_gas_limit(prev.gas_limit)?;
        let mut head = record.header.head(parent.e, parent.execution_root);
        let hub = metis_protocol::addresses::L2_REQUEST_HUB.into_array();
        let normal = record.header.kind == NORMAL;
        let reveal_witnesses = signed.map(|record| &record.key_reveal_witnesses[..]);
        let witness_count_matches = match reveal_witnesses {
            Some(witnesses) => record
                .key_reveal_witness_count()
                .map(|count| count == witnesses.len()),
            None => Ok(true),
        };
        if !normal {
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
                let transaction_failure = if record.body.predicate() == INVALID_TRANSACTION {
                    // Reopen the original CL parent. Discipline cannot fund or
                    // change the transaction trial that establishes this fault.
                    let trial = NativeParent::open_sections(
                        context.schedule,
                        Hash(parent.consensus_root),
                        sections,
                    )?;
                    let input = Input::from_ssz_bytes(&record.original_input)
                        .map_err(|e| anyhow::anyhow!("input SSZ: {e:?}"))?;
                    let h = Header {
                        beneficiary: trial.producer(&record)?.into(),
                        parent_hash: parent.execution_hash.into(),
                        parent_beacon_block_root: Some(parent.block_id.into()),
                        number: parent
                            .e
                            .checked_add(1)
                            .context("execution height overflow")?,
                        timestamp: record.body.context.execution_time,
                        slot_number: Some(record.header.height),
                        base_fee_per_gas: prev
                            .next_block_base_fee(alloy_eips::eip1559::BaseFeeParams::ethereum()),
                        gas_limit: expected_gas,
                        excess_blob_gas: Some(0),
                        blob_gas_used: Some(0),
                        ..Default::default()
                    };
                    let begin = super::normal::Begin {
                        schedule: context.schedule,
                        chain_id: context.chain_id,
                        execution_genesis: context.execution_genesis,
                        da_price,
                        penalty_gwei: trial.penalty_gwei(),
                        projection: context.projection,
                        origin_storage_root: context.origin_storage_root,
                    };
                    trial.begin_transaction_trial(&record, &input, reveal_witnesses, hub)?;
                    Some(super::normal::failed_transaction(begin, &h, el, &input)?)
                } else {
                    None
                };
                return Ok(VerifiedHeight {
                    head,
                    block: None,
                    auth_roots: auth,
                    transaction_failure,
                });
            }
            native = NativeParent::open_sections(
                context.schedule,
                Hash(parent.consensus_root),
                sections,
            )?;
            // Execute the attributed proposal as NORMAL; only discipline was committed on chain.
            record.header.kind = NORMAL;
        }
        let input = Input::from_ssz_bytes(&record.original_input)
            .map_err(|e| anyhow::anyhow!("input SSZ: {e:?}"))?;
        let h: Header = decode_exact(raw_header)?;
        ensure!(
            h.timestamp == record.body.context.execution_time
                && (!normal || record.header.time >= h.timestamp)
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
            !normal || effects.root.0 == record.header.consensus_root,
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
                        == normal),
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
                da_price,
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
        if normal {
            head.e = number;
            head.execution_root = result.public.post_root.0;
        }
        Ok(VerifiedHeight {
            head,
            block: normal.then_some(result),
            auth_roots: auth,
            transaction_failure: None,
        })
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

/// Signed sequential replay from an independently approved parent.
pub struct RangeReplay {
    outbox_domain: Option<B256>,
    outbox: Option<metis_protocol::bridge::Checkpoint>,
    head: metis_protocol::normal::Head,
    instance: B256,
    chain_id: u64,
    execution_genesis: u64,
    authority: Authority,
    finality: Finality,
    published: Anchor,
    history_facts: HistoryFacts,
    pending: Option<Anchor>,
    applied: Applied,
    origin_storage_root: Option<B256>,
    published_auth_version: [u8; 32],
    ethereum_genesis: B256,
}

enum Evidence<'a> {
    Signed(&'a ReplayRecord),
    Conditional(&'a mut Fold),
}

impl RangeReplay {
    pub fn from_genesis(
        head: metis_protocol::normal::Head,
        identity: GenesisIdentity,
        outbox_domain: Option<B256>,
        authority: Authority,
        evidence: &serde_json::Value,
    ) -> Result<Self> {
        Schedule::for_genesis(
            identity.instance,
            head.block_id.into(),
            identity.protocol_version,
            head.time,
        )?;
        Self::open_genesis(
            head,
            identity,
            outbox_domain,
            authority,
            Finality::LightClient,
            evidence,
        )
    }

    fn open_genesis(
        head: metis_protocol::normal::Head,
        identity: GenesisIdentity,
        outbox_domain: Option<B256>,
        authority: Authority,
        finality: Finality,
        evidence: &serde_json::Value,
    ) -> Result<Self> {
        let published = finality.anchor(&authority, evidence)?;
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
        let applied = published.value_root(authority.as_json(), version)?;
        let ethereum_genesis = B256::from(authority.genesis_hash().0);
        Ok(Self {
            execution_genesis: head.e,
            outbox_domain,
            outbox: None,
            head,
            instance: identity.instance,
            chain_id: identity.chain_id,
            authority,
            finality,
            published,
            history_facts: HistoryFacts::default(),
            pending: None,
            applied: Applied::Root(applied),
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

    /// The published L1 source.
    pub fn published(&self) -> &Anchor {
        &self.published
    }

    /// The authentication version the published L1 source is held under.
    pub fn published_auth_version(&self) -> [u8; 32] {
        self.published_auth_version
    }

    /// The authenticated successor not yet published, if any.
    pub fn pending(&self) -> Option<&Anchor> {
        self.pending.as_ref()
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
        self.advance_signed(
            ReplaySchedule::client(self.instance),
            raw,
            witness,
            header,
            requests,
            history,
        )
    }

    /// Reuse the exact schedule authenticated for DA and the signature journal.
    pub fn advance_signed(
        &mut self,
        schedule: ReplaySchedule<'_>,
        raw: &[u8],
        witness: &[u8],
        header: &[u8],
        requests: &[Bytes],
        history: Option<&serde_json::Value>,
    ) -> Result<Option<super::normal::Public>> {
        let signed = ReplayRecord::decode_canonical(raw)?;
        let result = self.advance_inputs(
            schedule,
            signed.replay_inputs(),
            Evidence::Signed(&signed),
            witness,
            header,
            requests,
            history,
        )?;
        Ok(result.block.map(|b| b.public))
    }

    /// Enter conditional replay without carrying earlier Batch facts.
    pub fn into_state(mut self) -> StateParent<'static> {
        self.history_facts = HistoryFacts::default();
        StateParent {
            schedule: ReplaySchedule::client(self.instance),
            cursor: self,
        }
    }

    pub fn parent_state(&self) -> Result<ParentState> {
        Ok(ParentState {
            instance: self.instance,
            chain_id: self.chain_id,
            execution_genesis: self.execution_genesis,
            outbox_domain: self.outbox_domain,
            authority: self.authority.clone(),
            head: self.head.clone(),
            published: self
                .published
                .value_root(self.authority.as_json(), self.published_auth_version)?,
            applied: self.applied,
            published_auth_version: self.published_auth_version,
            origin_storage_root: self.origin_storage_root,
            outbox: self.outbox,
        })
    }

    /// The caller must authenticate the full parent and network independently.
    /// An ABI StateAnchor alone omits, among other fields, the CL time and
    /// the Origin account context. A cold retry must supply its UPDATE again.
    pub fn from_approved(parent: ParentState, opening: ParentOpening) -> Result<Self> {
        let ParentOpening {
            consensus,
            execution,
            published,
        } = opening;
        ensure!(
            parent.head.h != 0
                && parent.instance != B256::ZERO
                && parent.chain_id != 0
                && consensus.network_instance_id == parent.instance.0
                && execution.number >= parent.execution_genesis
                && consensus.head(execution.number, execution.state_root.0) == parent.head
                && execution.hash_slow().0 == parent.head.execution_hash,
            "joint parent opening mismatch"
        );
        parent.authority.check_published_schedule(&published)?;
        ensure!(
            parent.applied != Applied::Root([0; 32])
                && published
                    .value_root(parent.authority.as_json(), parent.published_auth_version)?
                    == parent.published
                && (execution.number == parent.execution_genesis
                    || parent.origin_storage_root.is_some())
                && (parent.outbox.is_none() || parent.outbox_domain.is_some()),
            "parent source or outbox mismatch"
        );
        let ethereum_genesis = B256::from(parent.authority.genesis_hash().0);
        Ok(Self {
            head: parent.head,
            instance: parent.instance,
            chain_id: parent.chain_id,
            execution_genesis: parent.execution_genesis,
            authority: parent.authority,
            finality: Finality::LightClient,
            ethereum_genesis,
            published,
            applied: parent.applied,
            published_auth_version: parent.published_auth_version,
            origin_storage_root: parent.origin_storage_root,
            outbox: parent.outbox,
            outbox_domain: parent.outbox_domain,
            pending: None,
            history_facts: HistoryFacts::default(),
        })
    }

    #[allow(clippy::too_many_arguments)]
    fn advance_inputs(
        &mut self,
        schedule: ReplaySchedule<'_>,
        input: ReplayInputs,
        evidence: Evidence<'_>,
        witness: &[u8],
        header: &[u8],
        requests: &[Bytes],
        history: Option<&serde_json::Value>,
    ) -> Result<VerifiedHeight> {
        ensure!(
            schedule.network() == self.instance,
            "unexpected replay schedule network"
        );
        let replay = ReplayWitness::open(&self.head, schedule, witness)?;
        let parent = self
            .published
            .value_root(self.authority.as_json(), self.published_auth_version)?;
        let new = history
            .map(|h| self.finality.successor(&self.authority, &self.published, h))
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
                successor.value_root(self.authority.as_json(), update_auth_version)? == plan,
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
        let signed = match &evidence {
            Evidence::Signed(record) => Some(*record),
            Evidence::Conditional(_) => None,
        };
        let result = replay.verify(
            &self.head,
            ReplayContext {
                outbox_domain: self.outbox_domain,
                schedule,
                chain_id: self.chain_id,
                execution_genesis: self.execution_genesis,
                publication_plan: plan.into(),
                updated_source: (parent != plan).then_some(plan),
                projection: (self.applied != Applied::Root(parent)).then_some(&projection),
                origin_storage_root: self.origin_storage_root,
                published: &self.published,
            },
            input,
            signed,
            header,
            requests,
        )?;
        if let Evidence::Conditional(fold) = evidence {
            fold.auth = metis_protocol::signature_batch::append_auth_height(
                fold.auth,
                result.head.h,
                &result.auth_roots,
            )?;
        }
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
        if let Some(block) = &result.block {
            self.outbox = block.outbox;
            self.origin_storage_root = Some(block.origin_storage_root);
            self.applied = Applied::Root(parent);
            if plan != parent {
                self.published = self.pending.take().context("missing verified successor")?;
                self.published_auth_version = update_auth_version;
            }
        }
        self.head = result.head.clone();
        Ok(result)
    }
}

/// The L1 source a parent execution state has projected.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Applied {
    /// The root of that source.
    Root([u8; 32]),

    /// Another source than the published one, whose root nothing has
    /// authenticated: the execution state holds the record of a source and
    /// not its root. The next NORMAL projects the published source. It is
    /// the state of a parent opened to start a Batch, and no post of a shard
    /// that started from an authenticated root.
    Unprojected,
}

/// Complete locally approved context, or the conditional post of a State shard.
/// Approval and verification of the other proof relations remain external.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ParentState {
    pub instance: B256,
    pub chain_id: u64,
    pub execution_genesis: u64,
    pub outbox_domain: Option<B256>,
    pub authority: Authority,
    pub head: metis_protocol::normal::Head,
    pub published: [u8; 32],
    pub published_auth_version: [u8; 32],
    pub applied: Applied,
    pub origin_storage_root: Option<B256>,
    pub outbox: Option<metis_protocol::bridge::Checkpoint>,
}

pub struct ParentOpening {
    pub consensus: metis_protocol::normal::Header,
    pub execution: Header,
    pub published: Anchor,
}

/// Once conditional replay starts there is no conversion to a signed cursor.
pub struct StateParent<'a> {
    cursor: RangeReplay,
    schedule: ReplaySchedule<'a>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Fold {
    pub replay: B256,
    pub auth: B256,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct BatchScope {
    pub schedule_commitment: B256,
    pub version: ProtocolVersion,
    pub start: u64,
    pub end: u64,
    pub parent_id: B256,
}

pub struct StateShard {
    pub batch: BatchScope,
    pub start: u64,
    pub post: ParentState,
    pub initial: Fold,
    pub cumulative: Fold,
    pub facts: HistoryFacts,
}

pub struct StateReplay<'a> {
    parent: StateParent<'a>,
    batch: BatchScope,
    sealed: u64,
    initial: Fold,
    cumulative: Fold,
}

impl<'a> StateParent<'a> {
    /// The Guest obtains the Genesis BlockID independently from its approved
    /// parent context and verifies the Witness prefix against journal word
    /// four. This path requires no compiled network activation dates.
    pub fn from_witness_genesis(
        schedule: ReplaySchedule<'a>,
        expected_block: B256,
        head: metis_protocol::normal::Head,
        identity: GenesisIdentity,
        outbox_domain: Option<B256>,
        authority: Authority,
        evidence: &serde_json::Value,
    ) -> Result<Self> {
        Self::from_witness_genesis_with(
            schedule,
            expected_block,
            head,
            identity,
            outbox_domain,
            authority,
            Finality::LightClient,
            evidence,
        )
    }

    /// [`from_witness_genesis`](Self::from_witness_genesis) with the choice
    /// of who shows that the L1 sources are finalized history: the
    /// authority's light client, or the caller. With
    /// [`Finality::External`](Finality::External) the
    /// caller takes over the whole obligation of the History proof for the
    /// History Facts a sealed shard returns
    /// ([proof.md §10.2](../../../docs/design/da-settlement/proof.md#102-history-facts-set)).
    /// A fact is the tuple of slot, Beacon block root and execution hash, and
    /// a finalized execution hash alone does not show the other two. The
    /// caller must show, under one authenticated finalized Beacon checkpoint
    /// that is not older than the greatest slot of the facts:
    ///
    /// - that the Beacon block root of every fact is canonical at its slot;
    /// - that the block of that root is associated with the completed
    ///   execution hash of the fact;
    /// - that the set it proves this for is the set the State shards
    ///   returned: the same facts under the same commitment, with none added
    ///   or left out.
    #[allow(clippy::too_many_arguments)]
    pub fn from_witness_genesis_with(
        schedule: ReplaySchedule<'a>,
        expected_block: B256,
        head: metis_protocol::normal::Head,
        identity: GenesisIdentity,
        outbox_domain: Option<B256>,
        authority: Authority,
        finality: Finality,
        evidence: &serde_json::Value,
    ) -> Result<Self> {
        ensure!(
            schedule.selected_version().is_some()
                && schedule.network() == identity.instance
                && expected_block.0 == head.block_id
                && schedule.plan().initial_version() == identity.protocol_version
                && schedule.plan().version_at(head.time) == identity.protocol_version,
            "unexpected Genesis identity or schedule"
        );
        Ok(Self {
            schedule,
            cursor: RangeReplay::open_genesis(
                head,
                identity,
                outbox_domain,
                authority,
                finality,
                evidence,
            )?,
        })
    }

    pub fn from_approved(
        schedule: ReplaySchedule<'a>,
        parent: ParentState,
        opening: ParentOpening,
    ) -> Result<Self> {
        ensure!(
            schedule.network() == parent.instance,
            "parent network mismatch"
        );
        Ok(Self {
            schedule,
            cursor: RangeReplay::from_approved(parent, opening)?,
        })
    }

    /// Who shows that the L1 sources of the heights replayed from here on
    /// are finalized history, as in
    /// [`from_witness_genesis_with`](Self::from_witness_genesis_with).
    ///
    /// A successor supplied but not yet published was checked as the mode
    /// before required. Under `External` its finality is the caller's to
    /// show, so it is not kept for the light client: the first height that
    /// needs it gets its History again.
    pub fn with_finality(mut self, finality: Finality) -> Self {
        if self.cursor.finality == Finality::External && finality == Finality::LightClient {
            self.cursor.pending = None;
        }
        self.cursor.finality = finality;

        self
    }

    fn prefix(&self, version: ProtocolVersion) -> Result<B256> {
        ensure!(
            self.schedule
                .selected_version()
                .is_none_or(|v| v == version),
            "Batch version outside Witness prefix"
        );
        version.rules()?;
        metis_protocol::proof_artifact::schedule_commitment(self.schedule.plan(), version)
    }

    pub fn batch(self, version: ProtocolVersion, end: u64) -> Result<StateReplay<'a>> {
        use metis_protocol::{
            proof_artifact::initial_replay_commitment,
            signature_batch::initial_auth_list_commitment,
        };
        let schedule_commitment = self.prefix(version)?;
        let sealed = self.cursor.head.h;
        ensure!(end > sealed, "empty Batch");
        let start = sealed + 1;
        let parent_id = self.cursor.head.block_id.into();
        let network = self.cursor.instance;
        let initial = Fold {
            replay: initial_replay_commitment(network, start, end, parent_id),
            auth: initial_auth_list_commitment(network, version, start, end, parent_id),
        };
        Ok(StateReplay {
            parent: self,
            batch: BatchScope {
                schedule_commitment,
                version,
                start,
                end,
                parent_id,
            },
            sealed,
            initial,
            cumulative: initial,
        })
    }

    /// The parent the next height replays from.
    pub fn parent_state(&self) -> Result<ParentState> {
        self.cursor.parent_state()
    }

    /// Go on inside a Batch from folds the caller holds, instead of the
    /// shard before as [`resume`](Self::resume) takes it. Nothing here shows
    /// that `fold` is the Batch's up to this parent, nor that `batch` is the
    /// Batch: the caller commits to both, for a check outside this replay.
    pub fn resume_at(self, batch: BatchScope, fold: Fold) -> Result<StateReplay<'a>> {
        ensure!(
            self.prefix(batch.version)? == batch.schedule_commitment,
            "disconnected State schedule"
        );
        let sealed = self.cursor.head.h;
        ensure!(
            batch.start <= sealed + 1 && sealed < batch.end,
            "disconnected State shard"
        );
        Ok(StateReplay {
            parent: self,
            batch,
            sealed,
            initial: fold,
            cumulative: fold,
        })
    }

    /// Resume a cold shard from the independently approved preceding output.
    /// Keep the original Batch domain even if the parent has no new EL block.
    pub fn resume(self, prior: &StateShard) -> Result<StateReplay<'a>> {
        ensure!(
            self.prefix(prior.batch.version)? == prior.batch.schedule_commitment,
            "disconnected State schedule"
        );
        let sealed = self.cursor.head.h;
        ensure!(
            self.cursor.parent_state()? == prior.post
                && prior.batch.start <= prior.start
                && prior.start <= sealed
                && sealed < prior.batch.end,
            "disconnected State shard"
        );
        Ok(StateReplay {
            parent: self,
            batch: prior.batch,
            sealed,
            initial: prior.cumulative,
            cumulative: prior.cumulative,
        })
    }
}

impl<'a> StateReplay<'a> {
    pub fn head(&self) -> &metis_protocol::normal::Head {
        self.parent.cursor.head()
    }

    /// Consume one line emitted by `metis-da inputs export --transitions`.
    /// The approved parent and Batch scope come from this cursor. This
    /// transport contains no authority to authenticate a signature.
    pub fn advance_export(&mut self, line: &[u8]) -> Result<UnsignedResult> {
        use ssz::{Decode, Encode};

        #[derive(serde::Deserialize)]
        #[serde(rename_all = "PascalCase", deny_unknown_fields)]
        struct Row {
            replay: Bytes,
            witness: Bytes,
            header: Bytes,
            requests: Vec<Bytes>,
            #[serde(rename = "BAL")]
            bal: Option<Bytes>,
            source: Option<serde_json::Value>,
        }

        let row: Row = serde_json::from_slice(line)?;
        let inputs = ReplayInputs::from_ssz_bytes(&row.replay)
            .map_err(|e| anyhow::anyhow!("replay SSZ: {e:?}"))?;
        ensure!(
            inputs.as_ssz_bytes() == row.replay,
            "noncanonical replay inputs"
        );
        if inputs.header.kind == NORMAL {
            let header: Header = decode_exact(&row.header)?;
            let bal = row.bal.context("missing NORMAL access list")?;
            ensure!(
                Some(keccak256(&bal)) == header.block_access_list_hash,
                "NORMAL access list mismatch"
            );
        } else {
            ensure!(
                row.bal.is_none(),
                "unexpected access list on CL-only height"
            );
        }
        self.advance(
            inputs,
            &row.witness,
            &row.header,
            &row.requests,
            row.source.as_ref(),
        )
    }

    pub fn advance(
        &mut self,
        input: ReplayInputs,
        witness: &[u8],
        header: &[u8],
        requests: &[Bytes],
        history: Option<&serde_json::Value>,
    ) -> Result<UnsignedResult> {
        use ssz::Encode;

        let encoded = input.as_ssz_bytes();
        self.advance_folding(input, &encoded, witness, header, requests, history)
    }

    /// [`advance`](Self::advance) from the SSZ of the inputs, folded as given
    /// and not encoded again. The fold is the record's only if `encoded` is
    /// the canonical encoding, which is not checked here: the caller compares
    /// the fold with one over canonical bytes.
    pub fn advance_encoded(
        &mut self,
        encoded: &[u8],
        witness: &[u8],
        header: &[u8],
        requests: &[Bytes],
        history: Option<&serde_json::Value>,
    ) -> Result<UnsignedResult> {
        use ssz::Decode;

        let input = ReplayInputs::from_ssz_bytes(encoded)
            .map_err(|e| anyhow::anyhow!("replay SSZ: {e:?}"))?;
        self.advance_folding(input, encoded, witness, header, requests, history)
    }

    fn advance_folding(
        &mut self,
        input: ReplayInputs,
        encoded: &[u8],
        witness: &[u8],
        header: &[u8],
        requests: &[Bytes],
        history: Option<&serde_json::Value>,
    ) -> Result<UnsignedResult> {
        use metis_protocol::proof_artifact::append_replay_height;

        let height = input.header.height;
        ensure!(
            self.head().h < self.batch.end
                && height == self.head().h + 1
                && input.body.context.protocol_version == self.batch.version,
            "outside State Batch"
        );
        let mut fold = Fold {
            replay: append_replay_height(self.cumulative.replay, height, encoded)?,
            ..self.cumulative
        };
        let result = self.parent.cursor.advance_inputs(
            self.parent.schedule,
            input,
            Evidence::Conditional(&mut fold),
            witness,
            header,
            requests,
            history,
        )?;
        self.cumulative = fold;
        Ok(result.into_unsigned())
    }

    /// Only the History set drains here. Both commitments and any pending
    /// authenticated UPDATE continue into the next shard.
    pub fn seal_shard(&mut self) -> Result<StateShard> {
        ensure!(self.head().h > self.sealed, "empty State shard");
        let post = self.parent.cursor.parent_state()?;
        let shard = StateShard {
            batch: self.batch,
            start: self.sealed + 1,
            post,
            initial: self.initial,
            cumulative: self.cumulative,
            facts: self.parent.cursor.take_history_facts(),
        };
        self.sealed = self.head().h;
        self.initial = self.cumulative;
        Ok(shard)
    }

    pub fn finish_batch(self) -> Result<StateParent<'a>> {
        ensure!(
            self.sealed == self.batch.end,
            "unsealed or incomplete State Batch"
        );
        Ok(self.parent)
    }
}

/// Slot of the first L1Origin record, and the slots of one record.
const ORIGIN_RECORDS_SLOT: u64 = 2;
const ORIGIN_RECORD_SLOTS: u64 = 4;

/// The latest L1Origin record `(blockNumber, timestamp, blockHash, stateRoot,
/// ethereumNetworkIdentity, authenticationVersion)` in the execution state
/// `root`, opened from `nodes`. Storage: slot 0 holds `latestSequence` (low
/// 8 bytes) and slot 1 `ethereumNetworkIdentity`, which every record shares;
/// `records` is the array from slot 2 on, four slots per record, the first
/// packing `blockNumber` (low 8 bytes) and `timestamp`.
/// `capacity` is `L1Origin.CAPACITY`, the protocol version's
/// `OriginCapacity`. The storage root of the account comes with the record.
pub fn latest_origin(
    root: B256,
    nodes: Vec<Bytes>,
    origin: alloy_primitives::Address,
    capacity: u64,
) -> Result<([U256; 6], B256)> {
    ensure!(capacity != 0, "L1Origin without capacity");

    let state = crate::State::open(root, nodes, vec![])?;
    let account = state.account(origin)?.context("missing L1Origin")?;
    let slot = |key: U256| state.storage_value(key, account.storage_root);
    let low64 = |word: U256| U256::from(word.as_limbs()[0]);
    let latest = low64(slot(U256::ZERO)?).to::<u64>() % capacity;
    let base = U256::from(ORIGIN_RECORDS_SLOT + ORIGIN_RECORD_SLOTS * latest);
    let packed = slot(base)?;
    let record = [
        low64(packed),
        low64(packed >> 64),
        slot(base + U256::from(1))?,
        slot(base + U256::from(2))?,
        slot(U256::from(1))?,
        slot(base + U256::from(3))?,
    ];
    Ok((record, account.storage_root))
}

/// What opens a parent state against its two roots, for [`open_parent`].
pub struct ParentEvidence<'a> {
    /// SSZ `normal::Header` of the parent height.
    pub header: &'a [u8],

    /// RLP of the execution header the parent header names by hash: the
    /// parent's own block for a NORMAL, else the last block before it.
    pub execution_header: &'a [u8],

    /// L1 source the parent CL state publishes.
    pub published: Anchor,

    /// Authentication version the source was published under. It enters the
    /// source's value root, so the parent CL state authenticates it.
    pub published_auth_version: [u8; 32],

    /// CL frontier opening the `L1_ANCHOR` leaf against the parent consensus root.
    pub source_frontier: &'a [u8],

    /// Execution trie nodes, against the parent execution root, of the
    /// L1Origin account, its slots 0 and 1 and the four slots of its latest
    /// record.
    pub origin_nodes: Vec<Bytes>,
}

/// A parent state read from openings against its own two roots. It is
/// consistent with the headers and roots it was given, and no more: nothing
/// yet says that it is the parent the caller means, nor names what no parent
/// state holds. [`approve`](Self::approve) adds both.
pub struct OpenedParent {
    instance: B256,
    authority: Authority,
    head: metis_protocol::normal::Head,
    published: [u8; 32],
    published_auth_version: [u8; 32],
    projected: bool,
    origin_storage_root: B256,
    opening: ParentOpening,
}

/// What the caller trusts of a parent from outside its state, for
/// [`OpenedParent::approve`].
pub struct ParentApproval {
    /// BlockID of the parent the caller means, for example that of the
    /// accepted anchor.
    pub block_id: [u8; 32],

    pub chain_id: u64,

    pub execution_genesis: u64,

    pub outbox_domain: Option<B256>,

    /// Outbox checkpoint of that parent.
    pub outbox: Option<metis_protocol::bridge::Checkpoint>,

    /// Root of the source the parent execution state has projected, as the
    /// post of the preceding shard holds it, for a caller that goes on with
    /// [`StateParent::resume`], which checks it with the rest of the parent
    /// against that post. `None` starts a Batch: the parent is then
    /// [`Applied::Unprojected`] unless its state projects the published
    /// source.
    pub applied: Option<[u8; 32]>,
}

/// Open the parent [`StateParent::from_approved`] takes against the parent's
/// own roots:
///
/// - the common head, from the parent's result header and the execution
///   header it names. The result header gives the height, time, consensus
///   root and execution hash, and its root gives the BlockID. It does not
///   carry the execution height or state root, so they are read from the
///   execution header whose hash it commits to;
/// - the published L1 source and the authentication version it was published
///   under, from the parent CL state (`L1_ANCHOR`), under the authority
///   given;
/// - the storage root of the L1Origin account and whether that source is
///   already projected into the execution state, from the account and its
///   latest record in the parent execution state. The record is read in the
///   layout of the version active at the parent's execution block, which is
///   the version before the Batch's when the Batch is the first of its
///   version.
///
/// The result is not approved: [`OpenedParent::approve`] binds it to the
/// BlockID the caller expects and takes the context no parent state names.
pub fn open_parent(
    schedule: ReplaySchedule<'_>,
    authority: Authority,
    evidence: ParentEvidence<'_>,
) -> Result<OpenedParent> {
    let instance = schedule.network();

    let consensus = metis_protocol::normal::Header::from_ssz_bytes(evidence.header)
        .map_err(|e| anyhow::anyhow!("parent header SSZ: {e:?}"))?;
    ensure!(
        consensus.network_instance_id == instance.0 && consensus.height > 0,
        "parent header outside this network"
    );
    ensure!(
        keccak256(evidence.execution_header).0 == consensus.execution_hash,
        "parent execution header mismatch"
    );
    let execution: Header = decode_exact(evidence.execution_header)?;

    let head = consensus.head(execution.number, execution.state_root.0);
    let version = evidence.published_auth_version;
    let source = evidence
        .published
        .value_root(authority.as_json(), version)?;
    metis_protocol::native::authenticate_source(
        NetworkInstanceID(Hash(instance.0)),
        Hash(head.consensus_root),
        evidence.source_frontier,
        source,
    )?;

    // The parent's execution block wrote the record under its own version.
    // The result header can be later than that block and the Batch can
    // select the next version, so neither gives the layout.
    let rules = schedule.plan().rules_at(execution.timestamp)?;
    let (record, origin_storage_root) = latest_origin(
        head.execution_root.into(),
        evidence.origin_nodes,
        metis_protocol::addresses::L1_ORIGIN,
        rules.origin_capacity,
    )?;
    let projected = record
        == [
            U256::from(evidence.published.number),
            U256::from(evidence.published.time),
            U256::from_be_bytes(evidence.published.execution),
            U256::from_be_bytes(evidence.published.state),
            U256::from_be_bytes(authority.genesis_hash().0),
            U256::from_be_bytes(version),
        ];

    Ok(OpenedParent {
        instance,
        authority,
        head,
        published: source,
        published_auth_version: version,
        projected,
        origin_storage_root,
        opening: ParentOpening {
            consensus,
            execution,
            published: evidence.published,
        },
    })
}

impl OpenedParent {
    /// The head the openings give.
    pub fn head(&self) -> &metis_protocol::normal::Head {
        &self.head
    }

    /// Whether the execution state has projected the published source. If
    /// not, the next NORMAL projects it.
    pub fn projected(&self) -> bool {
        self.projected
    }

    /// The parent for [`StateParent::from_approved`], once it is the one the
    /// caller means.
    pub fn approve(self, trusted: ParentApproval) -> Result<(ParentState, ParentOpening)> {
        ensure!(
            self.head.block_id == trusted.block_id,
            "opened parent is not the approved BlockID"
        );

        // The execution state holds the record of the source it projected
        // and not its root. That root is the published one, or the caller
        // gives it from the preceding shard, or it stays unknown.
        let applied = match (self.projected, trusted.applied) {
            (true, None) => Applied::Root(self.published),
            (false, None) => Applied::Unprojected,
            (projected, Some(root)) if projected == (root == self.published) => Applied::Root(root),
            _ => anyhow::bail!("applied source differs from the opened record"),
        };

        // A replay holds no L1Origin storage root before its first NORMAL:
        // until then the execution head is that of Genesis.
        let executed = self.opening.execution.number != trusted.execution_genesis;

        let parent = ParentState {
            instance: self.instance,
            chain_id: trusted.chain_id,
            execution_genesis: trusted.execution_genesis,
            outbox_domain: trusted.outbox_domain,
            authority: self.authority,
            head: self.head,
            published: self.published,
            published_auth_version: self.published_auth_version,
            applied,
            origin_storage_root: executed.then_some(self.origin_storage_root),
            outbox: trusted.outbox,
        };

        Ok((parent, self.opening))
    }
}
