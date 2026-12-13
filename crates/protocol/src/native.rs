//! Decode bounded parent state from Go's RLP Witness and authenticate its SSZ commitments.
use crate::{
    Hash, NetworkInstanceID,
    normal::{Bid, ReplayInputs, WitnessSections},
};
use alloy_primitives::U256;
use alloy_rlp::{RlpDecodable, decode_exact};
use anyhow::{Context as _, Result, ensure};
use metis_native_state::{MAX_SEQUENCERS, frontier::Frontier, namespace, state_path as path};
use tree_hash::TreeHash;
use tree_hash_derive::TreeHash;

mod ledger;
mod requests;
pub struct Effects {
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
    deposits: Vec<(crate::hub::HubRequest, bool)>,
    key_reveal_fees: Vec<KeyRevealFeeResolution>,
}

type Root = [u8; 32];
const MIN_KEY_REVEAL_TIMEOUT: u64 = 2;
const MAX_KEY_REVEAL_TIMEOUT: u64 = i64::MAX as u64;
#[derive(Clone, Default, RlpDecodable, TreeHash)]
struct Discipline {
    jail_until: u64,
    restricted: bool,
    exiting: bool,
    exited: bool,
}
#[derive(Clone, RlpDecodable, TreeHash)]
struct Bond {
    active: u64,
    pending: u64,
    qualified: bool,
}
#[derive(Clone, RlpDecodable, TreeHash)]
struct Identity {
    key: crate::KeyRecord,
    owner: [u8; 20],
    beneficiary: [u8; 20],
    permission: bool,
    creation: u64,
}
#[derive(Clone, PartialEq, Eq, Default, RlpDecodable, TreeHash)]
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
#[derive(RlpDecodable, TreeHash)]
struct Custody {
    bond: u64,
    pool: u64,
    penalty: u64,
    unpaid: u64,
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
                && (1024..=65536).contains(&self.max_transactions)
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
    slash: u64,
    jail: u64,
    custody: Custody,
    minimum: u64,
    max_bid: u64,
    beneficiary: [u8; 20],
    execution: ExecutionParameters,
}

pub struct NativeParent<'a> {
    network: NetworkInstanceID,
    frontier: Frontier<'a>,
    config: Config,
    members: Vec<Member>,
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
        Self::open_sections(network, parent, WitnessSections::decode(witness)?)
    }

    pub fn open_sections(
        network: NetworkInstanceID,
        parent: Hash,
        witness: WitnessSections<'a>,
    ) -> Result<NativeParent<'a>> {
        let mut encoded = witness.native_table;
        let mut rows = alloy_rlp::Header::decode_bytes(&mut encoded, true)?;
        let config = decode_exact(alloy_rlp::Header::decode_bytes(&mut rows, false)?)?;
        let mut members = Vec::new();
        while !rows.is_empty() {
            ensure!(members.len() < MAX_SEQUENCERS, "invalid native table size");
            members.push(decode_exact(alloy_rlp::Header::decode_bytes(
                &mut rows, false,
            )?)?);
        }
        ensure!(!members.is_empty(), "empty native member table");
        let mut state = NativeParent {
            network,
            frontier: Frontier::open(network, parent, witness.native_frontier)
                .map_err(anyhow::Error::msg)?,
            config,
            members,
        };
        state
            .execution()
            .next_gas_limit(state.execution().target_gas_limit)?;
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
        for (i, m) in self.members.iter().enumerate() {
            let k = (i as u64 + 1).to_le_bytes();
            let identity = &m.identity;
            let id = identity.key.key_id;
            put(namespace::KEY_RECORD, &id, key_record_root(&identity.key))?;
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
            container(&[c.minimum.tree_hash_root().0, c.max_bid.tree_hash_root().0]),
        )?;
        put(
            namespace::ECONOMICS,
            &[],
            container(&[
                c.slash.tree_hash_root().0,
                c.reward.tree_hash_root().0,
                c.jail.tree_hash_root().0,
                c.delay.tree_hash_root().0,
                c.key_reveal_timeout.tree_hash_root().0,
            ]),
        )?;
        for (ns, root) in [
            (namespace::CUSTODY, c.custody.tree_hash_root()),
            (namespace::QUEUE, c.ledger.queue.tree_hash_root()),
            (
                namespace::LAST_INDEX,
                (self.members.len() as u64).tree_hash_root(),
            ),
            (namespace::HEAP_SIZE, c.ledger.heap.tree_hash_root()),
            (namespace::HUB_CONSUMPTION, c.consumed.tree_hash_root()),
            (namespace::DA, c.da.tree_hash_root()),
            (namespace::EXECUTION, c.execution.tree_hash_root()),
        ] {
            put(ns, &[], root.0)?;
        }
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
    pub fn price(&self, anchor: &crate::l1::Anchor) -> num_bigint::BigUint {
        let f = &self.config.da;
        crate::fees::price(
            &anchor.base_fee,
            &anchor.blob_fee,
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
    fn bidder_identity(&self, b: &Bid, open: u64) -> Result<&Identity> {
        let index = b.sequencer_index.checked_sub(1).context("zero bidder")?;
        let m = self
            .members
            .get(usize::try_from(index)?)
            .context("unknown bidder")?;
        ensure!(
            m.identity.permission
                && m.identity.beneficiary != [0; 20]
                && !m.discipline.exited
                && !m.discipline.restricted
                && !m.discipline.exiting
                && m.discipline.jail_until <= open
                && b.amount <= self.config.max_bid
                && m.bond
                    .active
                    .checked_sub(self.config.minimum)
                    .is_some_and(|budget| b.amount <= budget),
            "ineligible bid"
        );
        Ok(&m.identity)
    }
    /// Apply the authenticated outcome using the prefix reproduced by the EVM and the authenticated source plan.
    pub fn apply(
        mut self,
        r: &ReplayInputs,
        witnesses: Option<&[crate::key_reveal::KeyRevealSidecar]>,
        requests: &[crate::hub::HubRequest],
        hub: [u8; 20],
        updated_source: Option<Root>,
        outbox: Option<crate::bridge::Checkpoint>,
    ) -> Result<Effects> {
        self.bidder(&r.winner.bid, r.open.open_time)?;
        ensure!(
            r.open.max_candidate_bytes == self.execution().max_candidate_bytes,
            "Open differs from parent byte limit"
        );
        let input =
            if r.header.kind != 2 && r.body.predicate != crate::normal::INVALID_CANDIDATE_SSZ {
                use ssz::Decode;
                let input = crate::normal::Input::from_ssz_bytes(&r.original_input)
                    .map_err(|_| anyhow::anyhow!("invalid candidate input"))?;
                ensure!(
                    (input.transactions.len() as u64 > self.execution().max_transactions)
                        == (r.body.predicate == crate::normal::INVALID_TRANSACTION_COUNT),
                    "candidate transaction count contradicts result"
                );
                Some(input)
            } else {
                None
            };
        let fault = r.body.key_reveal_fault()?;
        let key_penalty = r.header.kind == 3 && fault.is_some();
        let resolved = if r.header.kind == 1 || key_penalty {
            let input = input.context("missing canonical candidate")?;
            let policy = crate::SignaturePolicy::for_profile(r.open.protocol_profile)?;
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
                let keys = keys.map_err(|fault| {
                    anyhow::anyhow!(
                        "invalid candidate key reveal at index {} stage {}",
                        fault.index,
                        fault.stage
                    )
                })?;
                ensure!(
                    input.bid_gwei == r.winner.bid.amount,
                    "candidate quote differs"
                );
                keys
            }
        } else {
            Vec::new()
        };
        let parents = self.members.clone();
        for m in &mut self.members {
            m.qualify(self.config.minimum);
        }
        let index = usize::try_from(r.winner.bid.sequencer_index - 1)?;
        let mut withdrawals = vec![];
        let mut resolutions = EndBlockResolution::default();
        if r.header.kind == 1 {
            let e = r
                .open
                .parent
                .e
                .checked_add(1)
                .context("execution height overflow")?;
            withdrawals = self.payments(e)?;
            let winner = &mut self.members[index];
            winner.bond.active = winner
                .bond
                .active
                .checked_sub(r.winner.bid.amount)
                .context("bid exceeds active bond")?;
            let c = &mut self.config;
            c.custody.bond = c
                .custody
                .bond
                .checked_sub(r.winner.bid.amount)
                .context("invalid bond custody")?;
            c.custody.penalty = 0;
            let reward = if c.custody.pool >= c.reward {
                c.reward
            } else {
                0
            };
            c.custody.pool -= reward;
            let key = [
                &r.winner.bid.sequencer_index.to_le_bytes()[..],
                &winner.identity.beneficiary,
            ]
            .concat();
            for (ns, key, amount) in [
                (
                    namespace::VALIDATOR_BID,
                    c.beneficiary.to_vec(),
                    r.winner.bid.amount,
                ),
                (namespace::SEQUENCER_REWARD, key, reward),
            ] {
                if amount > 0 {
                    let (total, reserved) = self.reward(ns, &key)?;
                    self.set_reward(
                        ns,
                        &key,
                        total
                            .checked_add(U256::from(amount))
                            .context("reward overflow")?,
                        reserved,
                    )?;
                }
            }
            self.mature(r.open.execution_time, e)?;
            resolutions = self.consume(&parents, r, e, hub, requests, &resolved)?;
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
            let winner = &mut self.members[index];
            match r.header.kind {
                2 => {
                    winner.discipline.jail_until =
                        r.header.time.checked_add(c.jail).context("jail overflow")?;
                }
                3 => {
                    winner.bond.active = winner
                        .bond
                        .active
                        .checked_sub(c.slash)
                        .context("insufficient slash liability")?;
                    c.custody.bond = c
                        .custody
                        .bond
                        .checked_sub(c.slash)
                        .context("insufficient custody")?;
                    c.custody.penalty = c
                        .custody
                        .penalty
                        .checked_add(c.slash)
                        .context("penalty overflow")?;
                    winner.discipline.restricted = true;
                    winner.qualify(c.minimum);
                }
                _ => anyhow::bail!("unsupported result kind"),
            }
        }
        self.commit_table()?;
        Ok(Effects {
            root: self.root()?,
            withdrawals,
            deposit_outcomes: resolutions.deposits,
            key_reveal_fees: resolutions.key_reveal_fees,
        })
    }
}
impl Member {
    fn qualify(&mut self, minimum: u64) {
        if self.bond.active >= minimum {
            self.bond.qualified = true;
        } else if self.bond.qualified {
            self.discipline.exiting = true;
        }
        self.discipline.exited =
            self.discipline.exiting && self.bond.active == 0 && self.bond.pending == 0;
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::bridge::Checkpoint;
    use alloy_primitives::{B256, hex};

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
