//! Native consumption of the Hub prefix in enqueue order.
use super::{
    ledger::{CANCELLED, PENDING_KEY, RESERVED, Record},
    *,
};
use crate::hub::{HubRequest, MAX_REQUEST_PREFIX, kind};

use std::collections::BTreeSet;

use alloy_sol_types::SolValue;

use crate::key_reveal::{
    KeyRevealCommitment, KeyRevealFaultLocator, KeyRevealFaultStage, KeyRevealOutcome,
    KeyRevealSidecar, MAX_KEY_REVEALS_PER_CANDIDATE,
};

type ResolvedKeyReveals =
    std::result::Result<Vec<(HubRequest, crate::KeyRecord)>, KeyRevealFaultLocator>;

const MAX_PENDING_KEY_REQUESTS: u64 = 16;
const MAX_KEY_REVEAL_FEE_RESOLUTIONS: usize =
    MAX_REQUEST_PREFIX + MAX_KEY_REVEALS_PER_CANDIDATE as usize;

fn pending_index<'a>(request: &'a HubRequest, index: &'a [u8; 8]) -> Result<(u16, &'a [u8])> {
    match request.kind {
        kind::CREATE_SEQUENCER => Ok((
            namespace::PENDING_CREATION_BY_APPLICANT,
            request.applicant.as_slice(),
        )),
        kind::SET_SEQUENCER_KEY => Ok((namespace::PENDING_ROTATION_BY_SEQUENCER, index)),
        kind::APPOINT_VALIDATOR => Ok((namespace::PENDING_VALIDATOR_KEY, &[])),
        _ => anyhow::bail!("invalid pending key request kind"),
    }
}

impl NativeParent<'_> {
    /// Parent authentication failures propagate separately from a witnessed candidate fault.
    pub(super) fn resolve_key_reveals(
        &self,
        reveals: &[KeyRevealCommitment],
        witnesses: Option<&[KeyRevealSidecar]>,
        claimed: Option<&KeyRevealFaultLocator>,
        hub: [u8; 20],
        policy: &crate::SignaturePolicy,
    ) -> Result<ResolvedKeyReveals> {
        let mut resolved = Vec::with_capacity(reveals.len());
        let mut previous = 0;
        for (index, reveal) in reveals.iter().enumerate() {
            let index = u8::try_from(index)?;
            let fault = |stage: KeyRevealFaultStage| {
                Ok(Err(KeyRevealFaultLocator {
                    index,
                    stage: stage as u8,
                }))
            };
            if reveal.sequence <= previous {
                return fault(KeyRevealFaultStage::Sequence);
            }
            if reveal.sequence > self.config.consumed {
                return fault(KeyRevealFaultStage::Cursor);
            }
            previous = reveal.sequence;
            let Some((_, request)) = self.pending_key_request(reveal.sequence)? else {
                return fault(KeyRevealFaultStage::Status);
            };
            if request.keyID.0 != reveal.key_id {
                return fault(KeyRevealFaultStage::KeyId);
            }
            if !policy.allows(reveal.algorithm) {
                return fault(KeyRevealFaultStage::Algorithm);
            }
            let digest = crate::hub::request_pop_digest(
                request.instance.0,
                hub,
                request.sequence,
                reveal.key_id,
            );
            let outcome = if let Some(witnesses) = witnesses {
                policy.verify_key_reveal_witness(
                    self.network.0.0,
                    reveal,
                    &digest,
                    witnesses.get(usize::from(index)),
                )?
            } else {
                // The unsigned State relation is conditional on the Signature
                // journal authenticating these ordered outcomes.
                match claimed
                    .filter(|fault| fault.index == index)
                    .map(|fault| fault.stage)
                {
                    Some(stage) if stage == KeyRevealFaultStage::PublicKey as u8 => {
                        KeyRevealOutcome::InvalidPublicKey
                    }
                    Some(stage) if stage == KeyRevealFaultStage::PoP as u8 => {
                        KeyRevealOutcome::InvalidPoP
                    }
                    _ => KeyRevealOutcome::Valid,
                }
            };
            match outcome {
                KeyRevealOutcome::InvalidPublicKey => return fault(KeyRevealFaultStage::PublicKey),
                KeyRevealOutcome::InvalidPoP => return fault(KeyRevealFaultStage::PoP),
                KeyRevealOutcome::Valid => resolved.push((
                    request,
                    crate::KeyRecord {
                        algorithm: reveal.algorithm,
                        key_id: reveal.key_id,
                    },
                )),
            }
        }
        Ok(Ok(resolved))
    }

    fn pending_count(&self) -> Result<u64> {
        let count = self
            .read_value::<u64>(namespace::PENDING_KEY_COUNT, &[])?
            .context("missing pending key request count")?;
        ensure!(
            count <= MAX_PENDING_KEY_REQUESTS,
            "invalid pending key request count"
        );
        Ok(count)
    }

    fn pending_index_sequence(&self, ns: u16, key: &[u8]) -> Result<Option<u64>> {
        let sequence = self.read_value::<u64>(ns, key)?;
        ensure!(
            sequence.is_none_or(|n| n != 0 && n <= self.config.consumed),
            "invalid pending key index sequence"
        );
        Ok(sequence)
    }

    fn stage_key_request(&mut self, r: &HubRequest) -> Result<bool> {
        let index = r.entity.to_le_bytes();
        let (ns, key) = pending_index(r, &index)?;
        if self.pending_index_sequence(ns, key)?.is_some() {
            return Ok(false);
        }
        let count = self.pending_count()?;
        if count == MAX_PENDING_KEY_REQUESTS {
            return Ok(false);
        }
        let encoded: [u8; crate::hub::ITEM_BYTES] = r
            .abi_encode()
            .try_into()
            .map_err(|_| anyhow::anyhow!("invalid Hub item size"))?;
        self.store(namespace::PENDING_KEY, r.sequence, &encoded)?;
        self.store_value(ns, key, &r.sequence)?;
        self.store_value(namespace::PENDING_KEY_COUNT, &[], &(count + 1))?;
        Ok(true)
    }

    fn remove_pending_key(&mut self, r: &HubRequest) -> Result<()> {
        let index = r.entity.to_le_bytes();
        let (ns, key) = pending_index(r, &index)?;
        ensure!(
            self.pending_index_sequence(ns, key)? == Some(r.sequence),
            "invalid pending key request index"
        );
        let count = self
            .pending_count()?
            .checked_sub(1)
            .context("pending key request count underflow")?;
        self.delete(namespace::PENDING_KEY, r.sequence)?;
        self.frontier
            .write(path(self.network, ns, key), ns, None)
            .map_err(anyhow::Error::msg)?;
        self.store_value(namespace::PENDING_KEY_COUNT, &[], &count)
    }

    fn pending_key_request(&self, sequence: u64) -> Result<Option<(Record, HubRequest)>> {
        let rec: Record = self.item(ledger::REQUEST, sequence)?;
        ensure!(
            rec.sequence == sequence && (1..=CANCELLED).contains(&rec.status),
            "invalid authenticated request record"
        );
        if rec.status != PENDING_KEY {
            return Ok(None);
        }
        let encoded: [u8; crate::hub::ITEM_BYTES] = self.item(namespace::PENDING_KEY, sequence)?;
        let r = HubRequest::abi_decode_validate(&encoded)?;
        ensure!(
            r.sequence == sequence
                && r.instance.0 == self.network.0.0
                && rec.kind == r.kind
                && rec.applicant == r.applicant.into_array()
                && rec.recipient == r.recipient.into_array()
                && rec.entity == r.entity
                && rec.amount == r.amount
                && !r.keyID.is_zero()
                && matches!(
                    r.kind,
                    kind::CREATE_SEQUENCER | kind::SET_SEQUENCER_KEY | kind::APPOINT_VALIDATOR
                ),
            "invalid authenticated pending request"
        );
        Ok(Some((rec, r)))
    }

    fn cancel_pending_key(
        &mut self,
        mut rec: Record,
        r: HubRequest,
        outcomes: &mut EndBlockResolution,
    ) -> Result<()> {
        self.remove_pending_key(&r)?;
        rec.status = CANCELLED;
        self.save_request(&rec)?;
        outcomes.key_reveal_fees.push(KeyRevealFeeResolution {
            sequence: r.sequence,
            action: KeyRevealFeeAction::Refund,
        });
        if r.kind == kind::CREATE_SEQUENCER {
            outcomes.deposits.push((r, false));
        }
        Ok(())
    }

    fn key_in_use(&self, key: Root, except: Option<usize>) -> bool {
        self.config.validator.key_id == key
            || self
                .members
                .iter()
                .enumerate()
                .any(|(i, m)| Some(i) != except && m.identity.key.key_id == key)
    }

    pub(super) fn consume(
        &mut self,
        parents: &[Member],
        record: &ReplayInputs,
        e: u64,
        hub: [u8; 20],
        requests: &[HubRequest],
        resolved: &[(HubRequest, crate::KeyRecord)],
    ) -> Result<EndBlockResolution> {
        let height = record.header.height;
        let time = record.open.execution_time;
        let minimum = self.config.minimum;
        let delay = self.config.delay;
        let mut transferred = BTreeSet::new();
        let mut outcomes = EndBlockResolution::default();
        for (r, key) in resolved
            .iter()
            .map(|(r, k)| (r, Some(k.clone())))
            .chain(requests.iter().map(|r| (r, None)))
        {
            if key.is_none() {
                ensure!(
                    self.config.consumed.checked_add(1) == Some(r.sequence)
                        && r.instance.0 == self.network.0.0
                        && r.enqueued > 0
                        && r.enqueued <= height,
                    "invalid Hub request sequence or domain"
                );
            } else {
                self.remove_pending_key(r)?;
            }
            let id = crate::hub::request_id(r.instance.0, hub, r.sequence);
            let mut rec = Record {
                id,
                sequence: r.sequence,
                entity: r.entity,
                amount: r.amount,
                mature_at: 0,
                enqueue_e: 0,
                accepted_height: 0,
                accepted_time: 0,
                queue_position: 0,
                kind: r.kind,
                status: 1,
                applicant: r.applicant.into_array(),
                recipient: r.recipient.into_array(),
            };
            let k = r
                .entity
                .checked_sub(1)
                .and_then(|i| usize::try_from(i).ok());
            let parent = k.and_then(|i| parents.get(i));
            let m = k.and_then(|i| self.members.get(i));
            let owner = parent.zip(m).is_some_and(|(p, m)| {
                p.identity.owner == rec.applicant
                    && m.identity.owner == p.identity.owner
                    && !transferred.contains(&r.entity)
            });
            let revealed = key.is_some();
            let key = key.or_else(|| {
                (r.kind == kind::APPOINT_VALIDATOR && r.keyID.0 == self.config.validator.key_id)
                    .then(|| self.config.validator.clone())
            });
            let charged = matches!(
                r.kind,
                kind::APPOINT_VALIDATOR | kind::CREATE_SEQUENCER | kind::SET_SEQUENCER_KEY
            );
            if key.is_none() && charged {
                ensure!(!r.keyID.is_zero(), "empty Hub key commitment");
                let admissible = match r.kind {
                    kind::CREATE_SEQUENCER => {
                        self.members.len() < MAX_SEQUENCERS
                            && !r.applicant.is_zero()
                            && !r.recipient.is_zero()
                            && !r.beneficiary.is_zero()
                            && r.amount > 0
                            && self.config.custody.bond.checked_add(r.amount).is_some()
                    }
                    kind::SET_SEQUENCER_KEY => owner && m.is_some_and(|m| !m.discipline.exiting),
                    kind::APPOINT_VALIDATOR => !r.recipient.is_zero(),
                    _ => unreachable!("charged Hub request kind"),
                };
                if admissible && !self.key_in_use(r.keyID.0, None) && self.stage_key_request(r)? {
                    rec.status = PENDING_KEY;
                } else {
                    outcomes.key_reveal_fees.push(KeyRevealFeeResolution {
                        sequence: r.sequence,
                        action: KeyRevealFeeAction::Refund,
                    });
                    if r.kind == kind::CREATE_SEQUENCER {
                        outcomes.deposits.push((r.clone(), false));
                    }
                }
                self.save_request(&rec)?;
                self.config.consumed = r.sequence;
                continue;
            }
            let accepted = match r.kind {
                kind::TOP_UP => {
                    if let Some(m) = k.and_then(|k| self.members.get_mut(k)).filter(|m| {
                        parent.is_some()
                            && !m.discipline.exiting
                            && m.identity.creation < r.enqueued
                            && r.amount > 0
                            && self.config.custody.bond.checked_add(r.amount).is_some()
                    }) {
                        m.bond.active += r.amount;
                        self.config.custody.bond += r.amount;
                        m.qualify(minimum);
                        true
                    } else {
                        false
                    }
                }
                kind::FUND_REWARDS => {
                    if r.entity == 0
                        && r.amount > 0
                        && let Some(pool) = self.config.custody.pool.checked_add(r.amount)
                    {
                        self.config.custody.pool = pool;
                        true
                    } else {
                        false
                    }
                }
                kind::WITHDRAW_PRINCIPAL => {
                    if owner
                        && r.amount > 0
                        && !r.recipient.is_zero()
                        && m.is_some_and(|m| m.bond.active >= r.amount)
                        && time.checked_add(delay).is_some()
                        && (delay == 0 || self.config.ledger.heap < i32::MAX as u64)
                    {
                        let m = &mut self.members[k.unwrap()];
                        m.bond.active -= r.amount;
                        m.bond.pending += r.amount;
                        m.qualify(minimum);
                        self.config.custody.unpaid += r.amount;
                        self.config.custody.bond -= r.amount;
                        rec.mature_at = time + delay;
                        if delay > 0 {
                            self.push_maturity(&rec)?;
                        } else {
                            self.enqueue(&mut rec, e)?;
                        }
                        true
                    } else {
                        false
                    }
                }
                kind::CLAIM_BID | kind::CLAIM_REWARD => {
                    if r.amount > 0
                        && !r.recipient.is_zero()
                        && ((r.kind == kind::CLAIM_BID) == (r.entity == 0))
                    {
                        let (ns, key) = rec.reward_key();
                        let (total, reserved) = self.reward(ns, &key)?;
                        let amount = U256::from(r.amount);
                        if total - reserved >= amount {
                            self.set_reward(ns, &key, total, reserved + amount)?;
                            self.enqueue(&mut rec, e)?;
                            true
                        } else {
                            false
                        }
                    } else {
                        false
                    }
                }
                kind::SET_PARAMETERS => self.parameters(r.entity, r.values),
                kind::APPOINT_VALIDATOR => {
                    if !r.recipient.is_zero()
                        && let Some(key) = key.as_ref()
                        && (!revealed
                            || !self
                                .members
                                .iter()
                                .any(|m| m.identity.key.key_id == key.key_id))
                    {
                        self.config.validator = key.clone();
                        self.config.beneficiary = rec.recipient;
                        true
                    } else {
                        false
                    }
                }
                kind::CREATE_SEQUENCER => {
                    if self.members.len() < MAX_SEQUENCERS
                        && r.amount > 0
                        && !r.applicant.is_zero()
                        && !r.recipient.is_zero()
                        && !r.beneficiary.is_zero()
                        && self.config.custody.bond.checked_add(r.amount).is_some()
                        && let Some(key) = key.as_ref()
                        && !self.key_in_use(key.key_id, None)
                    {
                        let mut m = Member {
                            discipline: Discipline::default(),
                            bond: Bond {
                                active: r.amount,
                                pending: 0,
                                qualified: false,
                            },
                            identity: Identity {
                                key: key.clone(),
                                owner: rec.applicant,
                                beneficiary: r.beneficiary.into_array(),
                                permission: true,
                                creation: height,
                            },
                            nomination: Nomination::default(),
                        };
                        m.qualify(minimum);
                        self.members.push(m);
                        rec.entity = self.members.len() as u64;
                        self.config.custody.bond += r.amount;
                        true
                    } else {
                        false
                    }
                }
                kind::CANCEL_KEY_REQUEST => {
                    r.validate_cancel()?;
                    if let Some((record, target)) = self.pending_key_request(r.values[0])? {
                        let authorized = match target.kind {
                            kind::CREATE_SEQUENCER => {
                                target.applicant == r.applicant || r.values[1] == 1
                            }
                            kind::SET_SEQUENCER_KEY => {
                                target.applicant == r.applicant
                                    || self.members.iter().enumerate().any(|(i, m)| {
                                        i as u64 + 1 == target.entity
                                            && m.identity.owner == rec.applicant
                                    })
                            }
                            kind::APPOINT_VALIDATOR => r.values[1] == 1,
                            _ => unreachable!("authenticated pending key request kind"),
                        };
                        if authorized {
                            self.cancel_pending_key(record, target, &mut outcomes)?;
                        }
                        authorized
                    } else {
                        false
                    }
                }
                _ => {
                    if let Some(k) = k.filter(|k| *k < self.members.len()) {
                        let new_key = if r.kind == kind::SET_SEQUENCER_KEY {
                            key.as_ref().filter(|key| {
                                self.members[k].identity.key.key_id != key.key_id
                                    && !self.key_in_use(key.key_id, Some(k))
                            })
                        } else {
                            None
                        };
                        let m = &mut self.members[k];
                        match r.kind {
                            kind::EXIT if owner && !m.discipline.exiting => {
                                m.discipline.exiting = true;
                                m.qualify(minimum);
                                true
                            }
                            kind::APPROVE_SEQUENCER | kind::REVOKE_SEQUENCER
                                if !m.discipline.exiting =>
                            {
                                m.identity.permission = r.kind == kind::APPROVE_SEQUENCER;
                                true
                            }
                            kind::CONFIGURE_PAYOUT
                                if owner && !m.discipline.exiting && !r.recipient.is_zero() =>
                            {
                                m.identity.beneficiary = rec.recipient;
                                true
                            }
                            kind::SET_SEQUENCER_KEY
                                if owner && !m.discipline.exiting && new_key.is_some() =>
                            {
                                m.identity.key = new_key.unwrap().clone();
                                true
                            }
                            kind::NOMINATE_OWNER if owner && !m.discipline.exiting => {
                                m.nomination = if r.recipient.is_zero() {
                                    Nomination::default()
                                } else {
                                    Nomination {
                                        nominee: rec.recipient,
                                        sequence: r.sequence,
                                    }
                                };
                                true
                            }
                            kind::ACCEPT_OWNER
                                if !m.discipline.exiting
                                    && parent.is_some_and(|p| {
                                        p.nomination == m.nomination
                                            && p.nomination.nominee != [0; 20]
                                            && p.nomination.nominee == rec.applicant
                                            && p.nomination.sequence == r.values[0]
                                    }) =>
                            {
                                m.identity.owner = rec.applicant;
                                m.nomination = Nomination::default();
                                transferred.insert(r.entity);
                                true
                            }
                            kind::RESTORE_SEQUENCER
                                if !m.discipline.exiting && m.discipline.restricted =>
                            {
                                m.discipline.restricted = false;
                                true
                            }
                            _ => false,
                        }
                    } else {
                        false
                    }
                }
            };
            if accepted
                && matches!(r.kind, kind::EXIT | kind::ACCEPT_OWNER)
                && let Some(sequence) = self.pending_index_sequence(
                    namespace::PENDING_ROTATION_BY_SEQUENCER,
                    &r.entity.to_le_bytes(),
                )?
            {
                let (record, target) = self
                    .pending_key_request(sequence)?
                    .context("pending rotation index has no pending request")?;
                ensure!(
                    target.kind == kind::SET_SEQUENCER_KEY && target.entity == r.entity,
                    "invalid pending rotation index"
                );
                self.cancel_pending_key(record, target, &mut outcomes)?;
            }
            if kind::funded(r.kind) {
                outcomes.deposits.push((r.clone(), accepted));
            }
            if charged {
                let action = if revealed {
                    KeyRevealFeeAction::Settle
                } else {
                    KeyRevealFeeAction::Refund
                };
                outcomes.key_reveal_fees.push(KeyRevealFeeResolution {
                    sequence: r.sequence,
                    action,
                });
            }
            if accepted {
                if let Some(key) = key.as_ref() {
                    self.frontier
                        .write(
                            path(self.network, namespace::KEY_RECORD, &r.keyID.0),
                            namespace::KEY_RECORD,
                            Some(key_record_root(key)),
                        )
                        .map_err(anyhow::Error::msg)?;
                }
                rec.status = if matches!(
                    r.kind,
                    kind::WITHDRAW_PRINCIPAL | kind::CLAIM_BID | kind::CLAIM_REWARD
                ) {
                    RESERVED
                } else {
                    2
                };
            }
            if rec.status == RESERVED {
                rec.accepted_height = height;
                rec.accepted_time = time;
            }
            self.save_request(&rec)?;
            if !revealed {
                self.config.consumed = r.sequence;
            }
        }
        ensure!(
            outcomes.key_reveal_fees.len() <= MAX_KEY_REVEAL_FEE_RESOLUTIONS,
            "too many key reveal fee resolutions"
        );
        Ok(outcomes)
    }
    fn parameters(&mut self, family: u64, v: [u64; 5]) -> bool {
        match family {
            1 if v[2] > 0 && (v[0] | v[1]) != 0 && v[3] <= v[4] => {
                self.config.da = Fees {
                    blob: v[0],
                    execution: v[1],
                    rate: v[2],
                    minimum: v[3],
                    maximum: v[4],
                };
            }
            2 if v[0] > 0 && v[1] > 0 && v[2] <= v[0] && v[3] == 0 && v[4] == 0 => {
                self.config.minimum = v[0];
                self.config.max_bid = v[1];
                self.config.slash = v[2];
            }
            3 if v[1] <= i64::MAX as u64 && v[2] <= i64::MAX as u64 && v[3] == 0 && v[4] == 0 => {
                self.config.reward = v[0];
                self.config.jail = v[1];
                self.config.delay = v[2];
            }
            _ => return false,
        }
        true
    }
}
