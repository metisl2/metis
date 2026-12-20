//! Authenticated payment FIFO, maturity heap and historical request preimages.
use super::*;
use alloy_eips::eip4895::Withdrawal;
use ssz::{Decode, Encode};
use ssz_derive::{Decode, Encode};

pub(super) const REQUEST: u16 = 18;
const PAYMENT: u16 = 19;
const MATURITY_LIMIT: usize = 16;
const HEAP: u16 = 20;
pub(super) const RESERVED: u8 = 3;
pub(super) const PENDING_KEY: u8 = 5;
pub(super) const CANCELLED: u8 = 6;
pub(super) const EXPIRED: u8 = 7;
#[derive(Clone, TreeHash, Encode, Decode)]
pub(super) struct Record {
    pub id: Root,
    pub sequence: u64,
    pub entity: u64,
    pub amount: u64,
    pub mature_at: u64,
    pub enqueue_e: u64,
    pub accepted_height: u64,
    pub accepted_time: u64,
    pub queue_position: u64,
    pub pending_since_h: u64,
    pub expires_at_h: u64,
    pub kind: u8,
    pub status: u8,
    pub applicant: [u8; 20],
    pub recipient: [u8; 20],
    pub rejection_reason: u8,
}
impl Record {
    fn validate_principal(&self) -> Result<()> {
        ensure!(
            matches!(
                self.kind,
                crate::hub::kind::WITHDRAW_PRINCIPAL | crate::hub::kind::WITHDRAW_BID_BALANCE
            ) && self.amount > 0
                && self.recipient != [0; 20],
            "invalid queued principal"
        );
        Ok(())
    }
}
#[derive(Ord, PartialOrd, Eq, PartialEq, Copy, Clone, TreeHash, Encode, Decode)]
struct Maturity {
    at: u64,
    sequence: u64,
}
impl NativeParent<'_> {
    pub(super) fn item<T: Decode + TreeHash>(&self, ns: u16, index: u64) -> Result<T> {
        self.read_value(ns, &index.to_le_bytes())?
            .context("missing native ledger item")
    }
    pub(super) fn read_value<T: Decode + TreeHash>(
        &self,
        ns: u16,
        key: &[u8],
    ) -> Result<Option<T>> {
        self.frontier
            .read(path(self.network, ns, key), ns, |raw| {
                let v = T::from_ssz_bytes(raw).map_err(|_| "invalid native ledger SSZ")?;
                let root = v.tree_hash_root().0;
                Ok((v, root))
            })
            .map_err(anyhow::Error::msg)
    }
    pub(super) fn store<T: Encode + TreeHash>(&mut self, ns: u16, index: u64, v: &T) -> Result<()> {
        self.store_value(ns, &index.to_le_bytes(), v)
    }
    pub(super) fn store_value<T: Encode + TreeHash>(
        &mut self,
        ns: u16,
        key: &[u8],
        v: &T,
    ) -> Result<()> {
        self.frontier
            .store(
                path(self.network, ns, key),
                ns,
                v.tree_hash_root().0,
                v.as_ssz_bytes(),
            )
            .map_err(anyhow::Error::msg)
    }
    pub(super) fn delete(&mut self, ns: u16, index: u64) -> Result<()> {
        self.frontier
            .write(path(self.network, ns, &index.to_le_bytes()), ns, None)
            .map_err(anyhow::Error::msg)
    }
    pub(super) fn save_request(&mut self, r: &Record) -> Result<()> {
        let rejected_key = r.status == 1
            && matches!(
                r.kind,
                crate::hub::kind::CREATE_SEQUENCER
                    | crate::hub::kind::SET_SEQUENCER_KEY
                    | crate::hub::kind::APPOINT_VALIDATOR
            );
        ensure!(
            r.rejection_reason <= 7 && (r.rejection_reason != 0) == rejected_key,
            "invalid request rejection reason"
        );
        self.store(REQUEST, r.sequence, r)
    }
    pub(super) fn enqueue(&mut self, r: &mut Record, e: u64) -> Result<()> {
        r.validate_principal()?;
        let tail = self.config.ledger.queue.tail;
        self.store(PAYMENT, tail, &r.sequence)?;
        self.config.ledger.queue.tail = tail.checked_add(1).context("payment queue exhausted")?;
        r.enqueue_e = e;
        r.queue_position = tail;
        Ok(())
    }
    pub(super) fn push_maturity(&mut self, r: &Record) -> Result<()> {
        let mut i = self.config.ledger.heap;
        ensure!(i < i32::MAX as u64, "maturity heap exhausted");
        self.config.ledger.heap += 1;
        let item = Maturity {
            at: r.mature_at,
            sequence: r.sequence,
        };
        while i > 0 {
            let parent = (i - 1) / 2;
            let above = self.item::<Maturity>(HEAP, parent)?;
            if item >= above {
                break;
            }
            self.store(HEAP, i, &above)?;
            i = parent;
        }
        self.store(HEAP, i, &item)
    }
    pub(super) fn mature(&mut self, time: u64, e: u64) -> Result<()> {
        for _ in 0..MATURITY_LIMIT {
            let n = self.config.ledger.heap;
            if n == 0 {
                break;
            }
            let first = self.item::<Maturity>(HEAP, 0)?;
            if first.at > time {
                break;
            }
            let mut r = self.item::<Record>(REQUEST, first.sequence)?;
            ensure!(
                r.sequence == first.sequence && r.status == RESERVED && r.mature_at == first.at,
                "invalid maturity record"
            );
            let end = n - 1;
            if end > 0 {
                let tail = self.item::<Maturity>(HEAP, end)?;
                let mut i = 0;
                while 2 * i + 1 < end {
                    let mut child = 2 * i + 1;
                    let mut item = self.item::<Maturity>(HEAP, child)?;
                    if child + 1 < end {
                        let right = self.item::<Maturity>(HEAP, child + 1)?;
                        if right < item {
                            child += 1;
                            item = right;
                        }
                    }
                    if tail <= item {
                        break;
                    }
                    self.store(HEAP, i, &item)?;
                    i = child;
                }
                self.store(HEAP, i, &tail)?;
            }
            self.delete(HEAP, end)?;
            self.config.ledger.heap = end;
            self.enqueue(&mut r, e)?;
            self.save_request(&r)?;
        }
        Ok(())
    }
    pub(super) fn payments(&mut self, e: u64) -> Result<Vec<Withdrawal>> {
        let mut out = Vec::new();
        while out.len() < PAYMENT_LIMIT
            && self.config.ledger.queue.head < self.config.ledger.queue.tail
        {
            let head = self.config.ledger.queue.head;
            let seq = self.item::<u64>(PAYMENT, head)?;
            let mut r = self.item::<Record>(REQUEST, seq)?;
            ensure!(
                seq == r.sequence
                    && seq > 0
                    && seq <= self.config.consumed
                    && r.status == RESERVED
                    && r.enqueue_e < e
                    && r.queue_position == head,
                "invalid parent payment"
            );
            r.validate_principal()?;
            let index = self.config.ledger.queue.index;
            out.push(Withdrawal {
                index,
                validator_index: r.entity,
                address: r.recipient.into(),
                amount: r.amount,
            });
            self.historical.remove(&r.entity);
            let m = self
                .members
                .get_mut(&r.entity)
                .context("unknown payment entity")?;
            m.bond.pending = m
                .bond
                .pending
                .checked_sub(r.amount)
                .context("pending principal")?;
            m.discipline.exited = m.fully_exited();
            self.config.custody.unpaid = self
                .config
                .custody
                .unpaid
                .checked_sub(r.amount)
                .context("unpaid principal")?;
            r.status = 4;
            self.save_request(&r)?;
            self.delete(PAYMENT, head)?;
            self.config.ledger.queue.head = head + 1;
            self.config.ledger.queue.index =
                index.checked_add(1).context("withdrawal index overflow")?;
        }
        Ok(out)
    }
}
