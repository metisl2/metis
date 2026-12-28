//! Decode bounded parent state from Go's RLP Witness and authenticate its SSZ commitments.
use crate::{
    Hash, NetworkInstanceID,
    normal::{Bid, INVALID_PAYLOAD, NO_REVEAL, NORMAL, NativeReplay, WitnessSections},
};
use alloy_primitives::U256;
use alloy_rlp::{RlpDecodable, decode_exact};
use anyhow::{Context as _, Result, ensure};
pub use metis_native_state::frontier::verify_published;
use metis_native_state::{MAX_BOND_BOOST_BPS, qualification::registered_root};
use metis_native_state::{MAX_SEQUENCERS, frontier::Frontier, namespace, state_path as path};
use ssz::Encode;
use std::collections::{BTreeMap, BTreeSet};
use tree_hash::TreeHash;
use tree_hash_derive::TreeHash;

mod ledger;
mod requests;
const BASIS_POINTS: u64 = 10_000;
pub const PAYMENT_LIMIT: usize = 16;
pub const MAX_IDENTITY_UPDATES: usize = PAYMENT_LIMIT
    + crate::hub::MAX_REQUEST_PREFIX
    + crate::key_reveal::MAX_KEY_REVEALS_PER_CANDIDATE as usize;

#[derive(Default, Debug, Clone, Copy, PartialEq, Eq)]
pub struct RolePayments {
    pub coinbase: [u8; 20],
    pub fixed_gwei: u64,
    pub validator: [u8; 20],
    pub bid_gwei: u64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct IdentityUpdate {
    pub index: u64,
    pub owner: [u8; 20],
    pub exiting: bool,
    pub nominee: [u8; 20],
    pub nomination: u64,
}
pub struct Effects {
    pub consumed: u64,
    pub rewards: RolePayments,
    pub identities: Vec<IdentityUpdate>,
    pub root: Hash,
    pub withdrawals: Vec<alloy_eips::eip4895::Withdrawal>,
    pub deposit_outcomes: Vec<(crate::hub::HubRequest, bool)>,
    pub key_reveal_fees: Vec<KeyRevealFeeResolution>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(u8)]
pub enum KeyRevealFeeAction {
    Admit = 1,
    Settle = 2,
    Reject = 3,
    RefundTip = 4,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct KeyRevealFeeResolution {
    pub sequence: u64,
    pub action: KeyRevealFeeAction,
}

#[derive(Default)]
struct EndBlockResolution {
    reserved_bond: u128,
    reserved_bid: u128,
    deposits: Vec<(crate::hub::HubRequest, bool)>,
    key_reveal_fees: Vec<KeyRevealFeeResolution>,
}

type Root = [u8; 32];
const MIN_KEY_REVEAL_TIMEOUT: u64 = 2;
const MAX_KEY_REVEAL_TIMEOUT: u64 = i64::MAX as u64;
#[derive(Clone, Default, RlpDecodable, TreeHash, ssz_derive::Encode)]
struct Discipline {
    jail_until: u64,
    restricted: bool,
    exiting: bool,
    exited: bool,
}
#[derive(Clone, RlpDecodable, TreeHash, ssz_derive::Encode)]
struct Bond {
    active: u64,
    pending: u64,
    bid_balance: u64,
}
#[derive(Clone, RlpDecodable, TreeHash)]
struct Identity {
    key: crate::KeyRecord,
    owner: [u8; 20],
    beneficiary: [u8; 20],
    permission: bool,
    creation: u64,
}
#[derive(Clone, PartialEq, Eq, Default, RlpDecodable, TreeHash, ssz_derive::Encode)]
struct Nomination {
    nominee: [u8; 20],
    sequence: u64,
}
#[derive(Clone, RlpDecodable)]
struct Member {
    discipline: Discipline,
    bond: Bond,
    identity: Identity,
    nomination: Nomination,
}
#[derive(RlpDecodable)]
struct MemberRow {
    index: u64,
    member: Member,
}
#[derive(RlpDecodable, TreeHash)]
struct Queue {
    head: u64,
    tail: u64,
    index: u64,
}
#[derive(RlpDecodable)]
struct Ledger {
    queue: Queue,
    heap: u64,
}
#[derive(RlpDecodable, TreeHash)]
struct Fees {
    blob: u64,
    execution: u64,
    rate: u64,
    minimum: u64,
    maximum: u64,
}
#[derive(Clone, Copy, RlpDecodable, TreeHash)]
struct Custody {
    bond: u64,
    pool: u64,
    penalty: u64,
    unpaid: u64,
    bid_balance: u64,
}
#[derive(Clone, Copy, Debug, PartialEq, Eq, RlpDecodable, TreeHash)]
pub struct ExecutionParameters {
    pub target_gas_limit: u64,
    pub max_transactions: u64,
    pub max_candidate_bytes: u64,
}
impl ExecutionParameters {
    pub fn next_gas_limit(self, parent: u64) -> Result<u64> {
        ensure!(
            (30_000_000..=self.target_gas_limit).contains(&parent)
                && self.target_gas_limit <= i64::MAX as u64
                && (crate::normal::MIN_TRANSACTIONS..=crate::normal::MAX_TRANSACTIONS)
                    .contains(&self.max_transactions)
                && (crate::normal::MIN_CANDIDATE_BYTES..=crate::normal::MAX_CANDIDATE_BYTES)
                    .contains(&self.max_candidate_bytes),
            "invalid execution parameters"
        );
        Ok(parent + (parent / 1024 - 1).min(self.target_gas_limit - parent))
    }
    fn update(&mut self, v: [u64; 5]) -> bool {
        if v[..3] == [0; 3] || v[3..] != [0; 2] {
            return false;
        }
        let mut next = *self;
        for (field, value) in [
            &mut next.target_gas_limit,
            &mut next.max_transactions,
            &mut next.max_candidate_bytes,
        ]
        .into_iter()
        .zip(v)
        {
            if value != 0 {
                if value <= *field {
                    return false;
                }
                *field = value;
            }
        }
        if next.next_gas_limit(self.target_gas_limit).is_err() {
            return false;
        }
        *self = next;
        true
    }
}
#[derive(RlpDecodable)]
struct Config {
    ledger: Ledger,
    validator: crate::KeyRecord,
    delay: u64,
    key_reveal_timeout: u64,
    da: Fees,
    consumed: u64,
    reward: u64,
    slash_bps: u64,
    jail: u64,
    custody: Custody,
    minimum: u64,
    max_bid: u64,
    beneficiary: [u8; 20],
    execution: ExecutionParameters,
    max_bond: u64,
    boost_bps: u64,
    last: u64,
    has_index: bool,
    registered: Vec<u64>,
}

pub struct NativeParent<'a> {
    schedule: crate::ReplaySchedule<'a>,
    network: NetworkInstanceID,
    frontier: Frontier<'a>,
    config: Config,
    members: BTreeMap<u64, Member>,
    historical: BTreeSet<u64>,
}

fn container(fields: &[Root]) -> Root {
    tree_hash::merkle_root(fields.as_flattened(), fields.len()).0
}
fn key_record_root(key: &crate::KeyRecord) -> Root {
    key.tree_hash_root().0
}
fn commit_outbox(
    frontier: &mut Frontier,
    network: NetworkInstanceID,
    checkpoint: crate::bridge::Checkpoint,
) -> Result<()> {
    let root = container(&[
        checkpoint.identity.0,
        checkpoint.root.0,
        checkpoint.count.tree_hash_root().0,
    ]);
    frontier
        .write(
            path(network, namespace::OUTBOX, &[]),
            namespace::OUTBOX,
            Some(root),
        )
        .map_err(anyhow::Error::msg)
}

impl<'a> NativeParent<'a> {
    pub fn open(
        network: NetworkInstanceID,
        parent: Hash,
        witness: &'a [u8],
    ) -> Result<NativeParent<'a>> {
        Self::open_sections(
            crate::ReplaySchedule::client(network.0.0.into()),
            parent,
            WitnessSections::decode(witness)?,
        )
    }

    pub fn open_sections(
        schedule: crate::ReplaySchedule<'a>,
        parent: Hash,
        witness: WitnessSections<'a>,
    ) -> Result<NativeParent<'a>> {
        let network = NetworkInstanceID(Hash(schedule.network().0));
        let mut encoded = witness.native_table;
        let mut rows = alloy_rlp::Header::decode_bytes(&mut encoded, true)?;
        ensure!(encoded.is_empty(), "trailing native table data");
        let config: Config = decode_exact(alloy_rlp::Header::decode_bytes(&mut rows, false)?)?;
        registered_root(&config.registered, config.last).map_err(anyhow::Error::msg)?;
        ensure!(
            (config.has_index || (config.last == 0 && config.registered.is_empty()))
                && config.jail <= i64::MAX as u64
                && config.delay <= i64::MAX as u64
                && valid_auction([
                    config.minimum,
                    config.max_bid,
                    config.slash_bps,
                    config.max_bond,
                    config.boost_bps
                ]),
            "invalid auction parameters"
        );
        let mut members = BTreeMap::new();
        let mut historical = BTreeSet::new();
        // Only paid and explicitly targeted historical members can appear
        // alongside Reg. New creations have no parent row.
        let row_limit = config.registered.len() + PAYMENT_LIMIT + crate::hub::MAX_REQUEST_PREFIX;
        while !rows.is_empty() {
            ensure!(
                members.len() < row_limit,
                "native member row budget exceeded"
            );
            let MemberRow { index, member } =
                decode_exact(alloy_rlp::Header::decode_bytes(&mut rows, false)?)?;
            ensure!(
                config.has_index
                    && index <= config.last
                    && members
                        .last_key_value()
                        .is_none_or(|(&last, _)| last < index),
                "invalid native member order"
            );
            ensure!(
                member.discipline.exiting == config.registered.binary_search(&index).is_err()
                    && member.discipline.exited == member.fully_exited()
                    && member.identity.owner != [0; 20]
                    && member.identity.beneficiary != [0; 20]
                    && (member.nomination.nominee == [0; 20]) == (member.nomination.sequence == 0)
                    && (!member.discipline.exiting || member.nomination.sequence == 0),
                "invalid member lifecycle"
            );
            if member.discipline.exiting {
                historical.insert(index);
            }
            members.insert(index, member);
        }
        ensure!(
            config.registered.iter().all(|i| members.contains_key(i)),
            "missing registered member"
        );
        let mut state = NativeParent {
            schedule,
            network,
            frontier: Frontier::open(network, parent, witness.native_frontier)
                .map_err(anyhow::Error::msg)?,
            config,
            members,
            historical,
        };
        state
            .execution()
            .next_gas_limit(state.execution().target_gas_limit)?;
        for (&i, m) in &state.members {
            let id = m.identity.key.key_id;
            let k = i.to_le_bytes();
            let role = &m.identity;
            let mut identity = id.to_vec();
            identity.extend_from_slice(&role.owner);
            identity.extend_from_slice(&role.beneficiary);
            identity.push(u8::from(role.permission));
            identity.extend_from_slice(&role.creation.to_le_bytes());
            for (ns, bytes) in [
                (namespace::IDENTITY, identity),
                (namespace::BOND, m.bond.as_ssz_bytes()),
                (namespace::DISCIPLINE, m.discipline.as_ssz_bytes()),
                (namespace::NOMINATION, m.nomination.as_ssz_bytes()),
            ] {
                state
                    .frontier
                    .check_preimage(path(network, ns, &k), &bytes)
                    .map_err(anyhow::Error::msg)?;
            }
            ensure!(
                state.read_value::<u64>(namespace::SEQUENCER_BY_KEY_ID, &id)? == Some(i),
                "incorrect reverse sequencer key binding"
            );
        }
        state.commit_table()?;
        ensure!(state.root()? == parent, "native table commitment mismatch");
        Ok(state)
    }
    fn commit_table(&mut self) -> Result<()> {
        let mut put = |ns, key: &[u8], value| {
            self.frontier
                .write(path(self.network, ns, key), ns, Some(value))
                .map_err(anyhow::Error::msg)
        };
        for (&i, m) in &self.members {
            let k = i.to_le_bytes();
            let identity = &m.identity;
            let id = identity.key.key_id;
            put(namespace::KEY_RECORD, &id, key_record_root(&identity.key))?;
            put(namespace::SEQUENCER_BY_KEY_ID, &id, i.tree_hash_root().0)?;
            put(
                namespace::IDENTITY,
                &k,
                container(&[
                    id,
                    identity.owner.tree_hash_root().0,
                    identity.beneficiary.tree_hash_root().0,
                    identity.permission.tree_hash_root().0,
                    identity.creation.tree_hash_root().0,
                ]),
            )?;
            for (ns, root) in [
                (namespace::BOND, m.bond.tree_hash_root()),
                (namespace::DISCIPLINE, m.discipline.tree_hash_root()),
                (namespace::NOMINATION, m.nomination.tree_hash_root()),
            ] {
                put(ns, &k, root.0)?;
            }
        }
        let c = &self.config;
        ensure!(
            (MIN_KEY_REVEAL_TIMEOUT..=MAX_KEY_REVEAL_TIMEOUT).contains(&c.key_reveal_timeout),
            "invalid key reveal timeout"
        );
        let id = c.validator.key_id;
        put(namespace::KEY_RECORD, &id, key_record_root(&c.validator))?;
        put(
            namespace::VALIDATOR,
            &[],
            container(&[id, c.beneficiary.tree_hash_root().0]),
        )?;
        put(
            namespace::AUCTION,
            &[],
            container(&[
                c.minimum.tree_hash_root().0,
                c.max_bid.tree_hash_root().0,
                c.max_bond.tree_hash_root().0,
                c.boost_bps.tree_hash_root().0,
            ]),
        )?;
        put(
            namespace::ECONOMICS,
            &[],
            container(&[
                c.slash_bps.tree_hash_root().0,
                c.reward.tree_hash_root().0,
                c.jail.tree_hash_root().0,
                c.delay.tree_hash_root().0,
                c.key_reveal_timeout.tree_hash_root().0,
            ]),
        )?;
        put(
            namespace::REGISTERED,
            &[],
            registered_root(&c.registered, c.last).map_err(anyhow::Error::msg)?,
        )?;
        for (ns, root) in [
            (namespace::CUSTODY, c.custody.tree_hash_root()),
            (namespace::QUEUE, c.ledger.queue.tree_hash_root()),
            (namespace::HEAP_SIZE, c.ledger.heap.tree_hash_root()),
            (namespace::HUB_CONSUMPTION, c.consumed.tree_hash_root()),
            (namespace::DA, c.da.tree_hash_root()),
            (namespace::EXECUTION, c.execution.tree_hash_root()),
        ] {
            put(ns, &[], root.0)?;
        }
        self.frontier
            .write(
                path(self.network, namespace::LAST_INDEX, &[]),
                namespace::LAST_INDEX,
                c.has_index.then(|| c.last.tree_hash_root().0),
            )
            .map_err(anyhow::Error::msg)?;
        Ok(())
    }
    pub fn root(&self) -> Result<Hash> {
        self.frontier.root().map_err(anyhow::Error::msg)
    }
    pub fn execution(&self) -> ExecutionParameters {
        self.config.execution
    }
    pub fn validator(&self) -> &crate::KeyRecord {
        &self.config.validator
    }
    pub fn penalty_gwei(&self) -> u64 {
        self.config.custody.penalty
    }
    pub fn price(&self, anchor: &crate::l1::Anchor) -> u64 {
        let f = &self.config.da;
        crate::fees::price(
            anchor.base_fee,
            anchor.blob_fee,
            [f.blob, f.execution],
            f.rate,
            f.minimum,
            f.maximum,
        )
    }
    pub fn bidder(&self, b: &Bid, open: u64) -> Result<&crate::KeyRecord> {
        Ok(&self.bidder_identity(b, open)?.key)
    }
    pub fn beneficiary(&self, b: &Bid, open: u64) -> Result<[u8; 20]> {
        Ok(self.bidder_identity(b, open)?.beneficiary)
    }
    pub fn producer(&self, r: &crate::normal::ReplayFields) -> Result<[u8; 20]> {
        let time = r.body.context.open_time;
        if let Some(a) = r.body.auction() {
            return self.beneficiary(&a.bid, time);
        }
        ensure!(
            r.header.kind == NORMAL
                && !self.config.registered.iter().any(|i| {
                    let m = &self.members[i];
                    m.recoverable(self.config.minimum) && m.discipline.jail_until <= time
                }),
            "ineligible Validator production"
        );
        Ok(self.config.beneficiary)
    }
    fn bidder_identity(&self, b: &Bid, open: u64) -> Result<&Identity> {
        let mut eligible = None;
        for index in &self.config.registered {
            let m = &self.members[index];
            if m.recoverable(self.config.minimum)
                && m.discipline.jail_until <= open
                && *index == b.sequencer_index
            {
                eligible = Some(m);
            }
        }
        let m = eligible.context("ineligible bid")?;
        ensure!(
            b.amount <= self.config.max_bid && b.amount <= m.bond.bid_balance,
            "bid exceeds parent budget"
        );
        // Only a selected Bid is published. Recompute its key without asserting
        // optimality over bids that are unavailable to independent replay.
        let _score = weighted_score(
            b.amount,
            m.bond.active,
            self.config.minimum,
            self.config.max_bond,
            self.config.boost_bps,
        )?;
        Ok(&m.identity)
    }
    /// Check exactly the isolated E+1 FIFO reads. No payment or reveal
    /// mutation from this parent is carried into discipline.
    pub fn failed_prefix(
        mut self,
        r: &NativeReplay,
        witnesses: Option<&[crate::key_reveal::KeyRevealSidecar]>,
        hub: [u8; 20],
    ) -> Result<()> {
        ensure!(
            r.body.predicate() == crate::normal::INVALID_TRANSACTION,
            "unexpected prefix"
        );
        let input = r.candidate().context("missing failed candidate")?;
        let policy = crate::SignaturePolicy::enrollment(r.body.context.protocol_version)?;
        self.resolve_key_reveals(
            &input.key_reveals,
            witnesses,
            None,
            hub,
            &policy,
            r.header.height,
        )?
        .map_err(|_| anyhow::anyhow!("earlier invalid key reveal"))?;
        self.payments(
            r.body
                .context
                .parent
                .e
                .checked_add(1)
                .context("execution height overflow")?,
        )?;
        ensure!(self.historical.is_empty(), "unused historical member rows");
        Ok(())
    }

    /// Apply the authenticated outcome using the prefix reproduced by the EVM and the authenticated source plan.
    pub fn apply(
        self,
        r: &NativeReplay,
        witnesses: Option<&[crate::key_reveal::KeyRevealSidecar]>,
        requests: &[crate::hub::HubRequest],
        hub: [u8; 20],
        updated_source: Option<Root>,
        outbox: Option<crate::bridge::Checkpoint>,
    ) -> Result<Effects> {
        self.transition(
            r,
            witnesses,
            requests,
            hub,
            updated_source,
            outbox,
            r.header.kind == NORMAL,
        )
    }

    /// Called on a fresh parent after checking the actual disciplinary root.
    pub fn trial(
        self,
        r: &NativeReplay,
        witnesses: Option<&[crate::key_reveal::KeyRevealSidecar]>,
        requests: &[crate::hub::HubRequest],
        hub: [u8; 20],
        updated_source: Option<Root>,
        outbox: Option<crate::bridge::Checkpoint>,
    ) -> Result<Effects> {
        ensure!(
            r.header.kind == INVALID_PAYLOAD
                && matches!(
                    r.body.predicate(),
                    crate::normal::INVALID_EXECUTION_HASH
                        | crate::normal::INVALID_EXECUTION_BLOCK_SIZE
                ),
            "unexpected trial"
        );
        self.transition(r, witnesses, requests, hub, updated_source, outbox, true)
    }

    #[allow(clippy::too_many_arguments)]
    fn transition(
        mut self,
        r: &NativeReplay,
        witnesses: Option<&[crate::key_reveal::KeyRevealSidecar]>,
        requests: &[crate::hub::HubRequest],
        hub: [u8; 20],
        updated_source: Option<Root>,
        outbox: Option<crate::bridge::Checkpoint>,
        execute: bool,
    ) -> Result<Effects> {
        let coinbase = self.producer(r)?;
        ensure!(
            r.body.context.max_candidate_bytes == self.execution().max_candidate_bytes,
            "Open differs from parent byte limit"
        );
        if r.body.predicate() == crate::normal::INVALID_TRANSACTION_COUNT {
            crate::normal::invalid_extent(
                r.body.predicate(),
                r.body.key_reveal_fault()?,
                r.original().len() as u64,
                0,
                self.execution().max_transactions,
            )?;
        }
        let input = r.candidate();
        if let Some(input) = input {
            ensure!(
                (input.transactions.len() as u64 > self.execution().max_transactions)
                    == (r.body.predicate() == crate::normal::INVALID_TRANSACTION_COUNT),
                "candidate transaction count contradicts result"
            );
        }
        let fault = r.body.key_reveal_fault()?;
        let key_penalty = r.header.kind == INVALID_PAYLOAD && fault.is_some();
        let resolved = if execute || key_penalty {
            let input = input.context("missing canonical candidate")?;
            let policy = crate::SignaturePolicy::enrollment(r.body.context.protocol_version)?;
            let keys = self.resolve_key_reveals(
                &input.key_reveals,
                witnesses,
                fault,
                hub,
                &policy,
                r.header.height,
            )?;
            if key_penalty {
                let actual = keys
                    .err()
                    .context("key reveal penalty lacks an invalid reveal")?;
                ensure!(
                    Some(&actual) == fault,
                    "key reveal fault locator differs from the first objective fault"
                );
                Vec::new()
            } else {
                keys.map_err(|fault| {
                    anyhow::anyhow!(
                        "invalid candidate key reveal at index {} stage {}",
                        fault.index,
                        fault.stage
                    )
                })?
            }
        } else {
            Vec::new()
        };
        let parents = self.members.clone();
        let bid = r.body.auction().map(|a| &a.bid);
        let old_custody = self.config.custody;
        let mut rewards = RolePayments::default();
        let mut identities = Vec::new();
        let mut withdrawals = vec![];
        let mut resolutions = EndBlockResolution::default();
        if execute {
            let e = r
                .body
                .context
                .parent
                .e
                .checked_add(1)
                .context("execution height overflow")?;
            withdrawals = self.payments(e)?;
            self.config.custody.penalty = 0;
            rewards.coinbase = coinbase;
            rewards.validator = self.config.beneficiary;
            if let Some(bid) = bid {
                let winner = self
                    .members
                    .get_mut(&bid.sequencer_index)
                    .context("missing selected member")?;
                winner.bond.bid_balance = winner
                    .bond
                    .bid_balance
                    .checked_sub(bid.amount)
                    .context("bid exceeds balance")?;
                let c = &mut self.config;
                c.custody.bid_balance = c
                    .custody
                    .bid_balance
                    .checked_sub(bid.amount)
                    .context("invalid bid custody")?;

                let reward = if c.custody.pool >= c.reward {
                    c.reward
                } else {
                    0
                };
                c.custody.pool -= reward;
                rewards = RolePayments {
                    coinbase: winner.identity.beneficiary,
                    fixed_gwei: reward,
                    validator: c.beneficiary,
                    bid_gwei: bid.amount,
                };
            }
            self.mature(r.body.context.execution_time, e)?;
            resolutions = self.consume(&parents, r, e, hub, requests, &resolved)?;
            ensure!(self.historical.is_empty(), "unused historical member rows");
            for (&i, m) in &self.members {
                let after = m.hub_identity(i);
                if parents.get(&i).map(|p| p.hub_identity(i)) != Some(after) {
                    identities.push(after);
                }
            }
            ensure!(
                identities.len() <= MAX_IDENTITY_UPDATES,
                "too many identity updates"
            );
            old_custody.check_normal(&self.config.custody, &resolutions, &withdrawals, rewards)?;
            if let Some(checkpoint) = outbox {
                commit_outbox(&mut self.frontier, self.network, checkpoint)?;
            }
            if let Some(root) = updated_source {
                self.frontier
                    .write(
                        path(self.network, namespace::L1_ANCHOR, &[]),
                        namespace::L1_ANCHOR,
                        Some(root),
                    )
                    .map_err(anyhow::Error::msg)?;
            }
        } else {
            ensure!(
                requests.is_empty() && updated_source.is_none() && outbox.is_none(),
                "CL-only result has execution effects"
            );
            let c = &mut self.config;
            let bid = bid.context("missing auction for penalty")?;
            let winner = self
                .members
                .get_mut(&bid.sequencer_index)
                .context("missing selected member")?;
            winner.bond.bid_balance = winner
                .bond
                .bid_balance
                .checked_sub(bid.amount)
                .context("insufficient bid balance")?;
            c.custody.bid_balance = c
                .custody
                .bid_balance
                .checked_sub(bid.amount)
                .context("insufficient bid custody")?;
            c.custody.penalty = c
                .custody
                .penalty
                .checked_add(bid.amount)
                .context("penalty overflow")?;
            match r.header.kind {
                NO_REVEAL => {
                    if c.jail != 0 {
                        winner.discipline.jail_until =
                            r.header.time.checked_add(c.jail).context("jail overflow")?;
                    }
                }
                INVALID_PAYLOAD => {
                    let slash = u64::try_from(
                        (u128::from(winner.bond.active) * u128::from(c.slash_bps))
                            .div_ceil(u128::from(BASIS_POINTS)),
                    )?;
                    winner.bond.active = winner
                        .bond
                        .active
                        .checked_sub(slash)
                        .context("insufficient slash_bps liability")?;
                    c.custody.bond = c
                        .custody
                        .bond
                        .checked_sub(slash)
                        .context("insufficient custody")?;
                    c.custody.penalty = c
                        .custody
                        .penalty
                        .checked_add(slash)
                        .context("penalty overflow")?;
                    winner.discipline.restricted = true;
                }
                _ => anyhow::bail!("unsupported result kind"),
            }
            ensure!(
                old_custody.total() == c.custody.total(),
                "discipline altered custody"
            );
            // A candidate opened for an execution penalty consumes its historical
            // rows during the isolated NORMAL pass in the execution verifier.
            if !matches!(
                r.body.predicate(),
                crate::normal::INVALID_EXECUTION_HASH
                    | crate::normal::INVALID_EXECUTION_BLOCK_SIZE
                    | crate::normal::INVALID_TRANSACTION
            ) {
                ensure!(self.historical.is_empty(), "unused historical member rows");
            }
        }
        let totals = |members: &BTreeMap<u64, Member>| {
            members.values().fold([0u128; 3], |[a, b, p], m| {
                [
                    a + u128::from(m.bond.active),
                    b + u128::from(m.bond.bid_balance),
                    p + u128::from(m.bond.pending),
                ]
            })
        };
        let old = totals(&parents);
        let new = totals(&self.members);
        let c = &self.config.custody;
        for (i, before, after) in [
            (0, old_custody.bond, c.bond),
            (1, old_custody.bid_balance, c.bid_balance),
            (2, old_custody.unpaid, c.unpaid),
        ] {
            ensure!(
                old[i] + u128::from(after) == new[i] + u128::from(before),
                "member and custody changes differ"
            );
        }
        self.commit_table()?;
        Ok(Effects {
            consumed: self.config.consumed,
            rewards,
            identities,
            root: self.root()?,
            withdrawals,
            deposit_outcomes: resolutions.deposits,
            key_reveal_fees: resolutions.key_reveal_fees,
        })
    }
}
impl Member {
    fn fully_exited(&self) -> bool {
        self.discipline.exiting
            && self.bond.active == 0
            && self.bond.pending == 0
            && self.bond.bid_balance == 0
    }
    fn recoverable(&self, minimum: u64) -> bool {
        !self.discipline.exiting
            && self.identity.permission
            && !self.discipline.restricted
            && self.bond.active >= minimum
    }
    fn hub_identity(&self, index: u64) -> IdentityUpdate {
        let deleted = self.discipline.exited;
        IdentityUpdate {
            index,
            owner: if deleted {
                [0; 20]
            } else {
                self.identity.owner
            },
            exiting: self.discipline.exiting && !deleted,
            nominee: self.nomination.nominee,
            nomination: self.nomination.sequence,
        }
    }
}

impl Custody {
    fn total(&self) -> u128 {
        [
            self.bond,
            self.bid_balance,
            self.pool,
            self.unpaid,
            self.penalty,
        ]
        .into_iter()
        .map(u128::from)
        .sum()
    }
    fn check_normal(
        &self,
        new: &Self,
        resolutions: &EndBlockResolution,
        withdrawals: &[alloy_eips::eip4895::Withdrawal],
        rewards: RolePayments,
    ) -> Result<()> {
        use crate::hub::kind;
        let (mut bond, mut bid, mut pool) = (0u128, 0u128, 0u128);
        for (r, accepted) in &resolutions.deposits {
            if *accepted {
                let value = u128::from(r.amount);
                match r.kind {
                    kind::TOP_UP | kind::CREATE_SEQUENCER => bond += value,
                    kind::TOP_UP_BID => bid += value,
                    kind::FUND_REWARDS => pool += value,
                    _ => anyhow::bail!("unexpected deposit kind"),
                }
            }
        }
        let paid: u128 = withdrawals.iter().map(|w| u128::from(w.amount)).sum();
        ensure!(
            u128::from(self.bond) + bond == u128::from(new.bond) + resolutions.reserved_bond
                && u128::from(self.bid_balance) + bid
                    == u128::from(new.bid_balance)
                        + u128::from(rewards.bid_gwei)
                        + resolutions.reserved_bid
                && u128::from(self.pool) + pool
                    == u128::from(new.pool) + u128::from(rewards.fixed_gwei)
                && new.penalty == 0
                && u128::from(self.unpaid) + resolutions.reserved_bid + resolutions.reserved_bond
                    == u128::from(new.unpaid) + paid,
            "invalid normal custody changes"
        );
        Ok(())
    }
}

fn valid_auction([minimum, max_bid, slash_bps, max_bond, boost]: [u64; 5]) -> bool {
    minimum > 0
        && minimum < max_bond
        && max_bid > 0
        && slash_bps <= BASIS_POINTS
        && boost <= MAX_BOND_BOOST_BPS
}

pub fn weighted_score(
    amount: u64,
    active: u64,
    minimum: u64,
    max_bond: u64,
    boost_bps: u64,
) -> Result<U256> {
    ensure!(
        active >= minimum && minimum != 0 && max_bond > minimum && boost_bps <= MAX_BOND_BOOST_BPS,
        "invalid weighted bid inputs"
    );
    // Two u64 factors and at most 12,000 basis points fit in 142 bits.
    let span = U256::from(max_bond) - U256::from(minimum);
    let extra = U256::from(active.min(max_bond)) - U256::from(minimum);
    Ok(U256::from(amount) * (U256::from(BASIS_POINTS) * span + U256::from(boost_bps) * extra))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::bridge::Checkpoint;
    use alloy_primitives::{B256, hex};

    fn full_block_input() -> Result<(
        crate::normal::ReplayRecord,
        alloy_primitives::Bytes,
        Vec<crate::hub::HubRequest>,
    )> {
        let raw = include_bytes!("../../../spec/testvectors/requests/TestFullBlockSystemWork.json");
        let history: serde_json::Value = serde_json::from_slice(raw)?;
        let step = &history["Steps"][5];
        let bytes =
            |v: &serde_json::Value| serde_json::from_value::<alloy_primitives::Bytes>(v.clone());
        let record = crate::normal::ReplayRecord::decode_canonical(&bytes(&step["Record"])?)?;
        let witness = bytes(&step["Witness"])?;
        let prefix = bytes(&step["Requests"][0])?;
        assert_eq!(prefix[0], crate::hub::REQUEST_TYPE);
        Ok((record, witness, crate::hub::decode_prefix(&prefix[1..])?))
    }

    #[test]
    fn eligible_sequencer_precludes_validator_production() -> Result<()> {
        let (record, witness, _) = full_block_input()?;
        let network = NetworkInstanceID(Hash(record.body.context.network_instance_id));
        let parent = Hash(record.body.context.parent.consensus_root);
        let state = NativeParent::open(network, parent, &witness)?;
        let mut input = crate::normal::ReplayFields {
            header: record.header.clone(),
            body: record.body.clone(),
        };
        assert_eq!(input.header.kind, 1);
        state.producer(&input)?;
        input.body.production =
            crate::normal::Production::Validator(crate::normal::ValidatorProduction {
                payload: [0; 32],
            });
        assert_eq!(
            state.producer(&input).unwrap_err().to_string(),
            "ineligible Validator production"
        );
        Ok(())
    }

    #[test]
    fn sparse_member_authentication() -> Result<()> {
        let (record, witness, _) = full_block_input()?;
        let network = NetworkInstanceID(Hash(record.body.context.network_instance_id));
        let parent = Hash(record.body.context.parent.consensus_root);
        let sections = WitnessSections::decode(&witness)?;
        let original: Vec<alloy_primitives::Bytes> = decode_exact(sections.native_table)?;
        let mut state = NativeParent::open_sections(
            crate::ReplaySchedule::client(network.0.0.into()),
            parent,
            sections,
        )?;
        assert_eq!(state.config.registered, (0..18).collect::<Vec<_>>());
        assert_eq!(state.members.len(), 18);
        let mut zero = record.body.auction().unwrap().bid.clone();
        zero.sequencer_index = 2;
        zero.amount = 0;
        // Member 2 withdrew one Gwei below the minimum. Registration was
        // preserved and restoring that Gwei permits only a zero-price bid.
        assert!(state.bidder(&zero, record.body.context.open_time).is_err());
        state.members.get_mut(&2).unwrap().bond.active += 1;
        state.bidder(&zero, record.body.context.open_time)?;
        zero.amount = 1;
        assert!(state.bidder(&zero, record.body.context.open_time).is_err());
        for case in ["missing", "duplicate", "order", "role"] {
            let mut rows = original.clone();
            match case {
                "missing" => {
                    rows.remove(1);
                }
                "duplicate" => rows.insert(1, rows[1].clone()),
                "order" => rows.swap(1, 2),
                _ => {
                    let mut raw = rows[1].to_vec();
                    let key = state.members[&0].identity.key.key_id;
                    let pos = raw.windows(32).position(|bytes| bytes == key).unwrap();
                    raw[pos] ^= 1;
                    rows[1] = raw.into();
                }
            }
            let table = alloy_rlp::encode(rows);
            assert!(
                NativeParent::open_sections(
                    crate::ReplaySchedule::client(network.0.0.into()),
                    parent,
                    WitnessSections {
                        native_table: &table,
                        ..sections
                    }
                )
                .is_err(),
                "{case}"
            );
        }
        Ok(())
    }

    #[test]
    fn fifo_rejects_non_principal_at_both_boundaries() -> Result<()> {
        let (record, witness, _) = full_block_input()?;
        let mut state = NativeParent::open(
            NetworkInstanceID(Hash(record.body.context.network_instance_id)),
            Hash(record.body.context.parent.consensus_root),
            &witness,
        )?;
        let e = record.body.context.parent.e + 1;
        let mut first = state.item::<ledger::Record>(ledger::REQUEST, 17)?;
        assert_eq!(first.queue_position, state.config.ledger.queue.head);
        assert_eq!(first.status, ledger::RESERVED);
        for kind in [
            3,
            4,
            crate::hub::kind::FUND_REWARDS,
            crate::hub::kind::FORCE_REMOVE_SEQUENCER,
        ] {
            first.kind = kind;
            let err = state.enqueue(&mut first, e).unwrap_err();
            assert_eq!(err.to_string(), "invalid queued principal");
            state.save_request(&first)?;
            let err = state.payments(e).unwrap_err();
            assert_eq!(err.to_string(), "invalid queued principal");
            assert_eq!(state.config.ledger.queue.head, first.queue_position);
        }
        Ok(())
    }

    #[test]
    fn reward_funding_overflow_aborts_candidate() -> Result<()> {
        let (record, witness, mut requests) = full_block_input()?;
        let network = NetworkInstanceID(Hash(record.body.context.network_instance_id));
        let parent = Hash(record.body.context.parent.consensus_root);
        let open = || NativeParent::open(network, parent, &witness);
        let hub = crate::addresses::L2_REQUEST_HUB.into_array();
        let apply = |items: &[crate::hub::HubRequest]| {
            let mut state = open()?;
            assert_eq!(state.config.reward, 1);
            // Synthetic arithmetic boundary. R is removed before any deposits.
            state.config.custody.pool = u64::MAX - 9;
            state.apply(
                record.native(),
                Some(&record.key_reveal_witnesses),
                items,
                hub,
                None,
                None,
            )
        };
        requests[0].amount = 10;
        let effects = apply(&requests[..1])?;
        assert_eq!(effects.rewards.fixed_gwei, 1);
        assert!(effects.deposit_outcomes.last().unwrap().1);
        for (first, second) in [(11, None), (6, Some(5))] {
            requests[0].amount = first;
            requests[1].amount = second.unwrap_or(0);
            let n = if second.is_some() { 2 } else { 1 };
            let error = apply(&requests[..n])
                .err()
                .context("accepted overflowing funding")?;
            assert_eq!(error.to_string(), "reward pool overflow");
            assert_eq!(open()?.root()?, parent);
        }
        for case in ["payer", "recipient", "entity", "amount"] {
            let mut forged = requests[0].clone();
            match case {
                "payer" => forged.applicant = hub.into(),
                "recipient" => forged.recipient = forged.applicant,
                "entity" => forged.entity = 1,
                _ => forged.amount = 0,
            }
            assert_eq!(
                apply(&[forged])
                    .err()
                    .context("accepted forged funding")?
                    .to_string(),
                "invalid reward funding"
            );
        }
        Ok(())
    }

    #[test]
    fn weighted_bid_arithmetic() -> Result<()> {
        for (max, boost, scores) in [
            (
                10_000,
                2_000,
                [
                    9_000_000_000u64,
                    9_212_000_000,
                    9_310_000_000,
                    9_720_000_000,
                ],
            ),
            (
                20_000,
                2_000,
                [
                    19_000_000_000,
                    19_012_000_000,
                    18_810_000_000,
                    18_720_000_000,
                ],
            ),
            (
                10_000,
                0,
                [9_000_000_000, 8_820_000_000, 8_550_000_000, 8_100_000_000],
            ),
        ] {
            for ((active, amount), expected) in [(1000, 100), (3000, 98), (5000, 95), (10000, 90)]
                .into_iter()
                .zip(scores)
            {
                assert_eq!(
                    weighted_score(amount, active, 1000, max, boost)?,
                    U256::from(expected)
                );
            }
        }
        assert_eq!(
            weighted_score(90, 20_000, 1000, 10_000, 2000)?,
            weighted_score(108, 1000, 1000, 10_000, 2000)?
        );
        assert!(weighted_score(90, 20_000, 1000, 10_000, 2001).is_err());
        assert!(weighted_score(1, 1000, 1000, 1000, 0).is_err());
        assert!(weighted_score(1, 999, 1000, 10000, 0).is_err());
        let high = weighted_score(u64::MAX, u64::MAX, 1, u64::MAX, 2000)?;
        assert_eq!(high.bit_len(), 142);
        // Independent decimal products of MAX * (MAX - 1) * 12000 and MAX * 12000.
        assert_eq!(
            high.to_string(),
            "4083388403051261560896412502527674679320000"
        );
        assert_eq!(
            weighted_score(u64::MAX, u64::MAX, 1, 2, 2000)?.to_string(),
            "221360928884514619380000"
        );
        Ok(())
    }
    #[test]
    fn outbox_state_vectors() -> Result<()> {
        let vector: serde_json::Value =
            serde_json::from_str(include_str!("../../../spec/testvectors/outbox-state.json"))?;
        let hash = |v: &serde_json::Value| -> Result<B256> { Ok(v.as_str().unwrap().parse()?) };
        let network = NetworkInstanceID(Hash(hash(&vector["network"])?.0));
        let parent = Hash(hash(&vector["absent"])?.0);
        let raw = hex::decode(vector["frontier"].as_str().unwrap())?;
        let mut frontier = Frontier::open(network, parent, &raw).map_err(anyhow::Error::msg)?;
        assert_eq!(
            path(network, namespace::OUTBOX, &[]),
            hash(&vector["path"])?.0
        );
        for row in vector["cases"].as_array().unwrap() {
            commit_outbox(
                &mut frontier,
                network,
                Checkpoint {
                    identity: hash(&row["identity"])?,
                    root: hash(&row["root"])?,
                    count: row["count"].as_u64().unwrap(),
                },
            )?;
            assert_eq!(
                frontier.root().map_err(anyhow::Error::msg)?.0,
                hash(&row["treeRoot"])?.0
            );
        }
        Ok(())
    }
}

#[cfg(test)]
mod execution_tests {
    use super::ExecutionParameters;
    use serde::Deserialize;

    #[derive(Deserialize)]
    struct Update {
        values: [String; 5],
        accepted: bool,
        expected: [String; 3],
    }
    #[test]
    fn execution_parameters() {
        let parse = |v: String| v.parse::<u64>().unwrap();
        let mut p = ExecutionParameters {
            target_gas_limit: 60_000_000,
            max_transactions: 4096,
            max_candidate_bytes: 1048576,
        };
        let rows: Vec<[String; 3]> = serde_json::from_str(include_str!(
            "../../../spec/testvectors/execution-parameters/gas-limit.json"
        ))
        .unwrap();
        for row in rows {
            let [parent, target, expected] = row.map(parse);
            let policy = ExecutionParameters {
                target_gas_limit: target,
                ..p
            };
            assert_eq!(
                policy.next_gas_limit(parent).ok(),
                (expected != 0).then_some(expected)
            );
        }
        let updates: Vec<Update> = serde_json::from_str(include_str!(
            "../../../spec/testvectors/execution-parameters/parameter-updates.json"
        ))
        .unwrap();
        for row in updates {
            assert_eq!(p.update(row.values.map(parse)), row.accepted);
            assert_eq!(
                [
                    p.target_gas_limit,
                    p.max_transactions,
                    p.max_candidate_bytes
                ],
                row.expected.map(parse)
            );
        }
    }
}
