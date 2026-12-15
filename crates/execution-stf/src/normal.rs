//! Execution portion of an Amsterdam NORMAL from the parent execution Witness.
//! The caller supplies the execution hashes and fee context authenticated by consensus.
use super::{
    BlockEnvironment, Profile, State, TransactionMeter, TransactionReceipt, execute_transaction,
    origin::system_call,
};
use alloy_consensus::Header;
use alloy_eips::{eip2935::HISTORY_STORAGE_ADDRESS, eip4788::BEACON_ROOTS_ADDRESS};
use alloy_eips::{
    eip4895::{GWEI_TO_WEI, Withdrawal},
    eip7685::Requests,
};
use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use alloy_rlp::decode_exact;
use alloy_sol_types::{SolCall, SolValue, sol};
use serde::{Deserialize, Serialize};
sol! {
    struct SequencerUpdate {
        uint64 index;
        address owner;
        bool exiting;
        address nominee;
        uint64 nomination;
    }
    function syncSequencers(SequencerUpdate[] updates);
    function resolve(uint64 sequence,address applicant,address recipient,uint64 amount,bool accepted);
    function resolveKeyRevealFee(uint64 sequence, uint8 action) returns (uint256 tipPaidWei);
}

use alloy_trie::{KECCAK_EMPTY, root::ordered_trie_root_encoded};
use anyhow::{Context as _, Result, ensure};
use eth_trie::Trie;
use metis_protocol::hub::{HubRequest, kind};
use metis_protocol::native::{
    IdentityUpdate, KeyRevealFeeAction, KeyRevealFeeResolution, MAX_IDENTITY_UPDATES, RolePayments,
};
use metis_protocol::normal::{Head, WitnessSections};

const HUB_QUEUE_CAPACITY: u64 = 128;
const SEQUENCERS_SLOT: u64 = 9;
const NOMINATIONS_SLOT: u64 = 10;

/// Values supplied by the verified consensus transition for this execution slice.
pub struct Context<'a> {
    pub outbox_domain: Option<B256>,
    pub parent_hash: B256,
    pub execution_hash: B256,
    pub chain_id: u64,
    pub execution_genesis: u64,
    pub da_price: u64,
    pub penalty_gwei: u64,
    pub upgrades: [u64; 2],
    pub release_code: &'a [Bytes],
    pub projection: Option<&'a [u8; 192]>,
    /// Mirror installed at the previous NORMAL. The initial mirror is opened against Genesis.
    pub origin_storage_root: Option<B256>,
    pub consumed: u64,
    pub rewards: RolePayments,
    pub identities: &'a [IdentityUpdate],
    pub withdrawals: &'a [Withdrawal],
    /// Deposit dispositions in the order derived by the native transition.
    pub deposit_outcomes: &'a [(metis_protocol::hub::HubRequest, bool)],
    /// Fee decisions in reveal order, followed by Hub consumption order.
    pub key_reveal_fees: &'a [KeyRevealFeeResolution],
    pub key_reveal_bytes: &'a [u8],
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Public {
    #[serde(flatten)]
    pub environment: BlockEnvironment,
    pub post_root: B256,
    pub results: Vec<TransactionReceipt>,
    pub execution_gas: u64,
    pub state_gas: u64,
}

/// Execute directly against the EL section of the Go archive Witness.
/// The caller derives withdrawals, source projection and request outcomes from the CL transition.
pub fn execute(
    context: Context<'_>,
    header_bytes: &[u8],
    transactions: &[Bytes],
    witness: &[u8],
) -> Result<Public> {
    let witness = WitnessSections::decode(witness)?;
    let parent: Head = decode_exact(witness.head)?;
    let h: Header = decode_exact(header_bytes)?;
    ensure!(
        parent.h.checked_add(1) == h.slot_number && parent.execution_hash == context.parent_hash.0,
        "Witness parent mismatch"
    );
    let el = ParentExecution::open(witness.execution, context.parent_hash, parent.e)?;
    ensure!(
        parent.execution_root == el.header.state_root.0,
        "Witness parent state root mismatch"
    );
    Ok(execute_block(context, h, transactions, el)?.public)
}

pub(super) struct ExecutedBlock {
    pub(super) outbox: Option<metis_protocol::bridge::Checkpoint>,
    pub(super) public: Public,
    pub(super) origin_storage_root: B256,
}

pub(super) fn execute_block(
    context: Context<'_>,
    h: Header,
    transactions: &[Bytes],
    el: ParentExecution,
) -> Result<ExecutedBlock> {
    let Context {
        outbox_domain,
        parent_hash,
        execution_hash,
        chain_id,
        execution_genesis,
        da_price,
        penalty_gwei,
        upgrades,
        release_code,
        projection,
        origin_storage_root,
        consumed,
        rewards,
        identities,
        withdrawals,
        deposit_outcomes,
        key_reveal_fees,
        key_reveal_bytes,
    } = context;
    ensure!(
        h.hash_slow() == execution_hash,
        "execution header hash mismatch"
    );
    ensure!(
        h.mix_hash == B256::ZERO && h.difficulty.is_zero(),
        "invalid Metis execution randomness or difficulty"
    );
    ensure!(h.parent_hash == parent_hash, "execution parent mismatch");
    ensure!(
        ordered_trie_root_encoded(transactions) == h.transactions_root,
        "transaction root mismatch"
    );
    ensure!(
        h.withdrawals_root
            == Some(alloy_consensus::proofs::calculate_withdrawals_root(
                withdrawals
            )),
        "withdrawal root mismatch"
    );
    ensure!(
        el.header.number.checked_add(1) == Some(h.number),
        "execution height mismatch"
    );
    let root = el.header.state_root;
    let parent_slot = el.header.slot_number.unwrap_or(0);
    ensure!(
        el.ancestors
            .keys()
            .next()
            .is_some_and(|&number| number >= execution_genesis),
        "execution ancestor before genesis"
    );
    let mut db = State::open(root, el.nodes, el.codes)?;
    db.ancestors = el.ancestors;
    db.genesis_number = execution_genesis;
    let profile: Profile = serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
    let spec_id = profile.spec_id()?;
    let origin = profile.addresses["L1Origin"];
    let parent_origin = db.account(origin)?.context("missing parent L1Origin")?;
    ensure!(
        origin_storage_root.is_none_or(|root| root == parent_origin.storage_root),
        "L1Origin differs from authenticated parent mirror"
    );
    let slot = h.slot_number.context("missing slot")?;
    let stage = |height| {
        if upgrades == [0, 0] {
            2
        } else {
            upgrades.partition_point(|h| *h <= height)
        }
    };
    ensure!(
        upgrades == [0, 0] || (upgrades[0] > 0 && upgrades[0] < upgrades[1]),
        "unordered Hub upgrades"
    );
    let from = stage(parent_slot);
    let target = stage(slot);
    let hub = profile.addresses["L2RequestHub"];
    let release_slot = U256::from(5);
    let layout_slot = U256::from(6);
    db.access
        .accounts
        .entry(hub)
        .or_default()
        .storage
        .update_reads([release_slot, layout_slot].into_iter());
    let mut account = db.account(hub)?.context("missing Hub")?;
    ensure!(
        db.storage(hub, release_slot)? == U256::from(from)
            && account.code_hash == profile.hub_hashes[from],
        "Hub predecessor release mismatch"
    );
    let layout = |stage| {
        U256::from_be_bytes(if stage == 2 {
            keccak256(b"METIS_HUB_LAYOUT_KEY_REVEAL").0
        } else {
            keccak256(b"METIS_HUB_LAYOUT_BYTES_QUEUE").0
        })
    };
    let old_layout = db.storage(hub, layout_slot)?;
    ensure!(
        old_layout == layout(from),
        "Hub predecessor layout mismatch"
    );
    for release in from + 1..=target {
        let hash = profile.hub_hashes[release];
        let code = release_code
            .iter()
            .find(|code| keccak256(code) == hash)
            .context("missing approved Hub release code")?;
        let a = db.access.accounts.entry(hub).or_default();
        a.account_info.code_update(
            Default::default(),
            &(profile.hub_hashes[from], Default::default()),
            hash,
            evm2::bytecode::Bytecode::new_raw_checked(code.clone())?,
        );
        a.storage.storage.entry(release_slot).or_default().update(
            Default::default(),
            &U256::from(from),
            U256::from(release),
        );
        db.codes.insert(hash, code.clone());
        account.code_hash = hash;
        db.put(hub, account)
            .set_storage(release_slot, U256::from(from), U256::from(release));
    }
    let new_layout = layout(target);
    if new_layout != old_layout {
        db.access
            .accounts
            .entry(hub)
            .or_default()
            .storage
            .storage
            .entry(layout_slot)
            .or_default()
            .update(Default::default(), &old_layout, new_layout);
        db.put(hub, account)
            .set_storage(layout_slot, old_layout, new_layout);
    }
    let base_fee = h.base_fee_per_gas.context("missing base fee")?;
    let treasury = profile.addresses["L2Treasury"];
    let environment = BlockEnvironment {
        profile: if target == 2 {
            profile.id
        } else {
            keccak256([profile.id.0, profile.hub_hashes[target].0].concat())
        },
        chain_id,
        number: h.number,
        slot,
        timestamp: h.timestamp,
        gas_limit: h.gas_limit,
        base_fee,
        excess_blob_gas: 0,
        da_price,
        coinbase: h.beneficiary,
        treasury,
        operations_vault: profile.addresses["L2OperationsVault"],
    };
    let block = environment.evm_block();
    for (addr, value) in [
        (
            BEACON_ROOTS_ADDRESS,
            h.parent_beacon_block_root.context("missing beacon root")?,
        ),
        (HISTORY_STORAGE_ADDRESS, parent_hash),
    ] {
        db.access.accounts.entry(addr).or_default();
        if db
            .account(addr)?
            .is_some_and(|a| a.code_hash != KECCAK_EMPTY)
        {
            system_call(
                spec_id,
                &mut db,
                block,
                chain_id,
                addr,
                Bytes::copy_from_slice(value.as_slice()),
            )?;
        }
    }
    if penalty_gwei != 0 {
        db.adjust_balance(
            treasury,
            U256::from(penalty_gwei) * U256::from(GWEI_TO_WEI),
            true,
        )?;
    }
    if let Some(projection) = projection {
        let mut data =
            keccak256(b"setOrigin((uint64,uint64,bytes32,bytes32,bytes32,bytes32))")[..4].to_vec();
        data.extend_from_slice(projection);
        system_call(spec_id, &mut db, block, chain_id, origin, data.into())?;
    }
    let escrow = profile.addresses["L2DepositEscrow"];
    db.access.accounts.entry(escrow).or_default();
    ensure!(
        db.account(escrow)?
            .is_some_and(|account| account.code_hash == profile.deposit_escrow_hash),
        "unapproved deposit escrow runtime"
    );
    ensure!(h.excess_blob_gas == Some(0), "unsupported blob environment");
    let mut meter = TransactionMeter::default();
    let mut results = Vec::with_capacity(transactions.len());
    let mut receipts = Vec::with_capacity(transactions.len());
    let mut bloom = alloy_primitives::Bloom::default();
    for tx in transactions {
        db.next_access_index();
        let (receipt, logs, result) =
            execute_transaction(&environment, spec_id, &mut meter, tx, &mut db)?;
        results.push(result);
        receipts.push(receipt);
        bloom.accrue_bloom(&logs);
    }
    db.next_access_index();
    ensure!(bloom == h.logs_bloom, "receipt bloom mismatch");
    ensure!(
        ordered_trie_root_encoded(&receipts) == h.receipts_root,
        "receipt root mismatch"
    );
    ensure!(
        meter.execution_gas.max(meter.state_gas) == h.gas_used,
        "block gas mismatch"
    );
    for withdrawal in withdrawals {
        db.adjust_balance(withdrawal.address, withdrawal.amount_wei(), true)?;
    }
    let (_, _, prefix) = system_call(
        spec_id,
        &mut db,
        block,
        chain_id,
        profile.addresses["L2RequestHub"],
        Bytes::copy_from_slice(&keccak256(b"dequeue()")[..4]),
    )?;
    let items = metis_protocol::hub::decode_prefix(&prefix, upgrades[1])?;
    let cursors = db.storage(hub, U256::from(3))?.to_le_bytes::<32>();
    let exported = u64::from_le_bytes(cursors[..8].try_into()?);
    let allocated = u64::from_le_bytes(cursors[8..16].try_into()?);
    ensure!(
        exported == consumed && allocated >= exported && allocated - exported <= HUB_QUEUE_CAPACITY,
        "inconsistent Hub cursor"
    );
    let mut requests = Requests::default();
    if !items.is_empty() {
        requests.push_request_with_type(metis_protocol::hub::REQUEST_TYPE, prefix.iter().copied());
    }
    let paid = credit_rewards(&mut db, h.beneficiary, rewards)?;
    let mut deposited = U256::ZERO;
    for (request, accepted) in deposit_outcomes {
        let accepted = *accepted;
        let held = HeldDeposit::verify(&mut db, escrow, treasury, request, accepted)?;
        let call = resolveCall {
            sequence: request.sequence,
            applicant: request.applicant,
            recipient: request.recipient,
            amount: request.amount,
            accepted,
        };
        let (_, _, output) = system_call(
            spec_id,
            &mut db,
            block,
            chain_id,
            escrow,
            call.abi_encode().into(),
        )?;
        ensure!(output.is_empty(), "unexpected resolve output");
        deposited += held.settle(&mut db, escrow, request, accepted)?;
    }
    for resolution in key_reveal_fees {
        let call = resolveKeyRevealFeeCall {
            sequence: resolution.sequence,
            action: resolution.action as u8,
        };
        let (_, _, raw) = system_call(
            spec_id,
            &mut db,
            block,
            chain_id,
            escrow,
            call.abi_encode().into(),
        )?;
        ensure!(raw.len() == 32, "invalid key reveal fee resolution output");
        let tip = resolveKeyRevealFeeCall::abi_decode_returns_validate(&raw)?;
        ensure!(
            resolution.action == KeyRevealFeeAction::Settle || tip.is_zero(),
            "invalid key reveal fee payout for action"
        );
        if !tip.is_zero() {
            distribute_key_reveal_tip(&mut db, escrow, h.beneficiary, tip)?;
        }
    }
    if !identities.is_empty() {
        let data = sync_input(identities)?;
        let mut expected = Vec::with_capacity(identities.len());
        for u in identities {
            let slot = mapping_slot(u.index, SEQUENCERS_SLOT);
            let nomination_slot = mapping_slot(u.index, NOMINATIONS_SLOT);
            let mut packed = [0u8; 32];
            if u.owner != [0; 20] {
                let prior = db.storage(hub, slot)?.to_be_bytes::<32>();
                packed[3..11].copy_from_slice(&prior[3..11]);
                packed[11] = u.exiting.into();
                packed[12..].copy_from_slice(&u.owner);
            }
            let mut nomination = [0u8; 32];
            nomination[4..12].copy_from_slice(&u.nomination.to_be_bytes());
            nomination[12..].copy_from_slice(&u.nominee);
            expected.push((
                slot,
                U256::from_be_bytes(packed),
                nomination_slot,
                U256::from_be_bytes(nomination),
            ));
        }
        let (_, _, output) = system_call(spec_id, &mut db, block, chain_id, hub, data)?;
        ensure!(
            output.is_empty(),
            "unexpected identity synchronization output"
        );
        for (slot, packed, nomination_slot, nomination) in expected {
            ensure!(
                db.storage(hub, slot)? == packed && db.storage(hub, nomination_slot)? == nomination,
                "inconsistent synchronized Hub identity"
            );
        }
    }
    let mut outbox = None;
    if let Some(domain) = outbox_domain {
        let (_, _, raw) = system_call(
            spec_id,
            &mut db,
            block,
            chain_id,
            profile.addresses["L2Outbox"],
            Bytes::copy_from_slice(&keccak256(b"executionCheckpoint()")[..4]),
        )?;
        outbox = metis_protocol::bridge::checkpoint(domain, &raw)?;
        if outbox.is_some() {
            requests.push_request_with_type(
                metis_protocol::bridge::OUTBOX_REQUEST_TYPE,
                raw.iter().copied(),
            );
        }
    }
    if !key_reveal_bytes.is_empty() {
        requests.push_request_with_type(
            metis_protocol::hub::KEY_REVEAL_TYPE,
            key_reveal_bytes.iter().copied(),
        );
    }
    ensure!(
        h.requests_hash == Some(requests.requests_hash()),
        "execution request commitment mismatch"
    );
    let mut accounts = db.materialize()?;
    let post_root = accounts.root_hash()?;
    ensure!(post_root == h.state_root, "execution root mismatch");
    let bal = alloy_eips::eip7928::bal::Bal::from(alloy_eips::eip7928::BlockAccessList::from(
        std::mem::take(&mut db.access),
    ));
    let mut before = paid + U256::from(penalty_gwei) * U256::from(GWEI_TO_WEI);
    for w in withdrawals {
        before += U256::from(w.amount) * U256::from(GWEI_TO_WEI);
    }
    let mut after = deposited;
    for account in bal
        .iter()
        .filter(|account| !account.balance_changes.is_empty())
    {
        let address = account.address;
        let pre = db.parent_account(address)?;
        before = before
            .checked_add(pre.unwrap_or_default().balance)
            .context("parent supply overflow")?;
        after = after
            .checked_add(db.account(address)?.unwrap_or_default().balance)
            .context("post supply overflow")?;
    }
    ensure!(before == after, "execution supply mismatch");
    bal.validate_gas_limit(h.gas_limit)?;
    alloy_eips::eip7928::validate_block_access_list(bal.as_slice(), transactions.len())?;
    ensure!(
        Some(bal.compute_hash()) == h.block_access_list_hash,
        "block access list mismatch"
    );
    let origin_account: alloy_trie::TrieAccount = decode_exact(
        accounts
            .get(keccak256(origin).as_slice())?
            .context("missing successor L1Origin")?,
    )?;
    Ok(ExecutedBlock {
        outbox,
        public: Public {
            environment,
            post_root,
            results,
            execution_gas: meter.execution_gas,
            state_gas: meter.state_gas,
        },
        origin_storage_root: origin_account.storage_root,
    })
}

fn credit_rewards(db: &mut State, coinbase: Address, rewards: RolePayments) -> Result<U256> {
    ensure!(
        coinbase == Address::from(rewards.coinbase),
        "reward recipient differs from header"
    );
    let mut paid = U256::ZERO;
    for (address, gwei) in [
        (coinbase, rewards.fixed_gwei),
        (Address::from(rewards.validator), rewards.bid_gwei),
    ] {
        if gwei == 0 {
            continue;
        }
        ensure!(!address.is_zero(), "empty reward recipient");
        let wei = U256::from(gwei) * U256::from(GWEI_TO_WEI);
        let before = db.account(address)?.unwrap_or_default().balance;
        db.adjust_balance(address, wei, true)?;
        let after = db
            .account(address)?
            .context("missing credited account")?
            .balance;
        ensure!(
            after.checked_sub(before) == Some(wei),
            "incorrect role payment"
        );
        paid += wei;
    }
    Ok(paid)
}

fn mapping_slot(index: u64, slot: u64) -> U256 {
    U256::from_be_bytes(keccak256((index, slot).abi_encode()).0)
}

fn sync_input(identities: &[IdentityUpdate]) -> Result<Bytes> {
    ensure!(
        (1..=MAX_IDENTITY_UPDATES).contains(&identities.len())
            && identities.is_sorted_by(|a, b| a.index < b.index),
        "invalid identity update set"
    );
    let updates = identities
        .iter()
        .map(|u| SequencerUpdate {
            index: u.index,
            owner: u.owner.into(),
            exiting: u.exiting,
            nominee: u.nominee.into(),
            nomination: u.nomination,
        })
        .collect();
    let data = syncSequencersCall { updates }.abi_encode();
    ensure!(
        data.len() == 68 + 160 * identities.len(),
        "invalid identity update length"
    );
    Ok(data.into())
}

const LIABILITY_SLOT: U256 = U256::from_limbs([2, 0, 0, 0]);
const PENDING: u8 = 1;
const ACCEPTED: u8 = 2;
const REFUNDABLE: u8 = 3;
const REFUNDED: u8 = 4;
const MEMBER_PENDING: u8 = 5;

struct HeldDeposit {
    liability: U256,
    balance: U256,
    details_slot: U256,
    details: [u8; 32],
    wei: U256,
}
impl HeldDeposit {
    fn verify(
        db: &mut State,
        escrow: Address,
        treasury: Address,
        r: &HubRequest,
        accepted: bool,
    ) -> Result<Self> {
        let slot = mapping_slot(r.sequence, 0);
        let details_slot = slot + U256::from(1);
        let payer = db.storage(escrow, slot)?;
        let details = db.storage(escrow, details_slot)?.to_be_bytes::<32>();
        let liability = db.storage(escrow, LIABILITY_SLOT)?;
        let balance = db
            .account(escrow)?
            .context("missing deposit escrow")?
            .balance;
        let wei = U256::from(r.amount) * U256::from(GWEI_TO_WEI);
        ensure!(
            r.amount > 0
                && r.sequence > 0
                && !r.applicant.is_zero()
                && payer == U256::from_be_slice(r.applicant.as_slice())
                && details[12..] == r.recipient[..]
                && details[4..12] == r.amount.to_be_bytes()
                && balance >= liability
                && liability >= wei,
            "invalid escrow deposit backing or terms"
        );
        ensure!(
            match r.kind {
                kind::TOP_UP | kind::TOP_UP_BID =>
                    details[3] == MEMBER_PENDING && r.applicant == r.recipient,
                kind::FUND_REWARDS =>
                    details[3] == PENDING
                        && accepted
                        && r.applicant == treasury
                        && r.recipient.is_zero(),
                kind::CREATE_SEQUENCER => details[3] == PENDING && !r.recipient.is_zero(),
                _ => false,
            },
            "invalid escrow status for request"
        );
        Ok(Self {
            liability,
            balance,
            details_slot,
            details,
            wei,
        })
    }

    fn settle(
        mut self,
        db: &mut State,
        escrow: Address,
        r: &HubRequest,
        accepted: bool,
    ) -> Result<U256> {
        let refund = !accepted && self.details[3] == MEMBER_PENDING;
        let debit = if accepted || refund {
            self.wei
        } else {
            U256::ZERO
        };
        self.details[3] = if accepted {
            ACCEPTED
        } else if refund {
            REFUNDED
        } else {
            REFUNDABLE
        };
        ensure!(
            db.storage(escrow, self.details_slot)? == U256::from_be_bytes(self.details)
                && db.storage(escrow, LIABILITY_SLOT)? == self.liability - debit,
            "invalid deposit resolution"
        );
        if !debit.is_zero() && (!refund || escrow != r.applicant) {
            db.adjust_balance(escrow, debit, false)?;
            if refund {
                let before = db.account(r.applicant)?.unwrap_or_default().balance;
                db.adjust_balance(r.applicant, debit, true)?;
                ensure!(
                    db.account(r.applicant)?
                        .context("missing refund recipient")?
                        .balance
                        .checked_sub(before)
                        == Some(debit),
                    "incorrect member refund"
                );
            }
            self.balance -= debit;
        }
        ensure!(
            db.account(escrow)?
                .context("missing deposit escrow")?
                .balance
                == self.balance,
            "invalid escrow debit"
        );
        Ok(if accepted { debit } else { U256::ZERO })
    }
}

fn distribute_key_reveal_tip(
    db: &mut State,
    escrow: Address,
    coinbase: Address,
    tip: U256,
) -> Result<()> {
    db.access.accounts.entry(escrow).or_default();
    let balance = db.account(escrow)?.unwrap_or_default().balance;
    ensure!(balance >= tip, "insufficient key reveal escrow backing");
    if escrow != coinbase {
        db.access.accounts.entry(coinbase).or_default();
        let balance = db.account(coinbase)?.unwrap_or_default().balance;
        ensure!(
            balance.checked_add(tip).is_some(),
            "key reveal fee recipient balance overflow"
        );
        db.adjust_balance(escrow, tip, false)?;
        db.adjust_balance(coinbase, tip, true)?;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::BlockEnv;
    use eth_trie::{EthTrie, MemoryDB};
    use std::sync::Arc;

    fn role_state() -> Result<State> {
        let mut trie = EthTrie::new(Arc::new(MemoryDB::new(false)));
        let key = keccak256(Address::with_last_byte(123));
        let account = alloy_trie::TrieAccount {
            balance: U256::from(5_000_000),
            ..Default::default()
        };
        trie.insert(key.as_slice(), &alloy_rlp::encode(account))?;
        let root = trie.root_hash()?;
        let proof = trie
            .get_proof(key.as_slice())?
            .into_iter()
            .map(Bytes::from)
            .collect();
        State::open(root, proof, vec![])
    }

    #[test]
    fn maximum_identity_sync() -> Result<()> {
        let profile: Profile = serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
        let hub = profile.addresses["L2RequestHub"];
        let raw: serde_json::Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/origin-queue-minbond/6.queue.json"
        ))?;
        let codes: Vec<Bytes> = serde_json::from_value(raw["Codes"].clone())?;
        let hash = profile.hub_hashes[2];
        let code = codes
            .into_iter()
            .find(|c| keccak256(c) == hash)
            .context("missing approved Hub bytecode")?;
        let mut db = role_state()?;
        db.codes.insert(hash, code);
        let account = db.put(
            hub,
            alloy_trie::TrieAccount {
                code_hash: hash,
                nonce: 1,
                ..Default::default()
            },
        );
        let mut updates = Vec::new();
        for i in 0..80u64 {
            if i < 64 {
                let word = U256::from(i + 1) | (U256::from(u64::from(i < 16)) << 160);
                account.set_storage(mapping_slot(i, SEQUENCERS_SLOT), U256::ZERO, word);
            }
            if (32..64).contains(&i) {
                continue;
            }
            let mut u = IdentityUpdate {
                index: i,
                owner: [0; 20],
                exiting: false,
                nominee: [0; 20],
                nomination: 0,
            };
            if i >= 16 {
                u.owner[19] = (i + 1) as u8;
                if i < 32 {
                    u.nominee[19] = (i + 2) as u8;
                    u.nomination = i + 1;
                }
            }
            updates.push(u);
        }
        let data = sync_input(&updates)?;
        assert_eq!(&data[..4], &[0x96, 0xf3, 0x8f, 0x05]);
        assert_eq!(data.len(), 7748);
        assert_eq!(updates.len(), 48);
        let (execution, state, output) = system_call(
            profile.spec_id()?,
            &mut db,
            BlockEnv::default(),
            761001,
            hub,
            data,
        )?;
        assert!(output.is_empty());
        assert_eq!((execution, state), (776692, 3133440));
        let state_budget = i64::try_from(
            evm2::Version::base(profile.spec_id()?)
                .gas_params
                .get(evm2::version::GasId::SstoreSetState)
                * evm2::evm::SYSTEM_MAX_SSTORES_PER_CALL,
        )?;
        let spill = (state - state_budget).max(0) as u64;
        assert_eq!(
            crate::origin::EXECUTION_BUDGET - execution - spill,
            2_656_588
        );
        assert_eq!((state_budget - state).max(0), 0);
        for size in [1, 16, 17, 32, 33, 47] {
            assert_eq!(sync_input(&updates[..size])?.len(), 68 + size * 160);
        }
        assert!(sync_input(&[]).is_err());
        updates.swap(0, 1);
        assert!(sync_input(&updates).is_err());
        updates.swap(0, 1);
        updates.push(IdentityUpdate {
            index: 80,
            ..updates[47]
        });
        assert!(sync_input(&updates).is_err());
        Ok(())
    }

    #[test]
    fn post_transaction_rewards() -> Result<()> {
        let a = Address::with_last_byte(77);
        let b = Address::with_last_byte(78);
        for (fixed, bid, validator) in [
            (0, 0, b),
            (3, 7, b),
            (0, 5, b),
            (8, 0, b),
            (u64::MAX, u64::MAX, a),
        ] {
            let mut db = role_state()?;
            db.next_access_index();
            let rewards = RolePayments {
                coinbase: a.into_array(),
                validator: validator.into_array(),
                fixed_gwei: fixed,
                bid_gwei: bid,
            };
            assert!(credit_rewards(&mut db, b, rewards).is_err());
            let total = credit_rewards(&mut db, a, rewards)?;
            let wei = |gwei: u64| U256::from(gwei) * U256::from(1_000_000_000);
            assert_eq!(total, wei(fixed) + wei(bid));
            let expected = if a == validator { total } else { wei(fixed) };
            assert_eq!(
                db.account(a)?.map(|v| v.balance),
                (!expected.is_zero()).then_some(expected)
            );
            let other = total - expected;
            assert_eq!(
                db.account(b)?.map(|v| v.balance),
                (!other.is_zero()).then_some(other)
            );
            assert_eq!(
                db.access.accounts.len(),
                usize::from(!expected.is_zero()) + usize::from(!other.is_zero())
            );
        }
        Ok(())
    }

    #[test]
    fn positive_reward_requires_its_account_opening() -> Result<()> {
        let coinbase = Address::with_last_byte(77);
        let validator = Address::with_last_byte(78);
        let mut trie = EthTrie::new(Arc::new(MemoryDB::new(false)));
        let account = alloy_rlp::encode(alloy_trie::TrieAccount {
            balance: U256::from(1),
            ..Default::default()
        });
        for address in [coinbase, validator] {
            trie.insert(keccak256(address).as_slice(), &account)?;
        }
        let root = trie.root_hash()?;
        // A proof for the proposer alone deliberately omits the Validator leaf.
        let nodes = trie
            .get_proof(keccak256(coinbase).as_slice())?
            .into_iter()
            .map(Bytes::from)
            .collect::<Vec<_>>();
        for bid_gwei in [0, 1] {
            let mut db = State::open(root, nodes.clone(), vec![])?;
            assert!(db.account(validator).is_err());
            let rewards = RolePayments {
                coinbase: coinbase.into_array(),
                validator: validator.into_array(),
                fixed_gwei: 1,
                bid_gwei,
            };
            let result = credit_rewards(&mut db, coinbase, rewards);
            if bid_gwei == 0 {
                assert_eq!(result?, U256::from(GWEI_TO_WEI));
                assert!(!db.access.accounts.contains_key(&validator));
            } else {
                assert_eq!(
                    result.unwrap_err().to_string(),
                    db.account(validator).unwrap_err().to_string()
                );
            }
        }
        Ok(())
    }

    #[test]
    fn native_and_evm_balance_changes_share_one_access_index() -> Result<()> {
        use alloy_consensus::{TxLegacy, transaction::Recovered};
        use alloy_eips::eip7928::{BalanceChange, BlockAccessIndex, BlockAccessList, NonceChange};

        let mut db = role_state()?;
        let sender = Address::with_last_byte(123);
        let recipient = Address::with_last_byte(124);
        db.next_access_index();
        db.adjust_balance(sender, U256::from(10), false)?;
        let tx = Recovered::new_unchecked(
            evm2::ethereum::TxEnvelope::Legacy(TxLegacy {
                gas_limit: 300_000,
                to: alloy_primitives::TxKind::Call(recipient),
                value: U256::from(25),
                ..Default::default()
            }),
            sender,
        );
        let executed = crate::evm(&mut db, evm2::SpecId::AMSTERDAM, 1, BlockEnv::default())
            .transact(&tx)?
            .detach();
        assert!(executed.result.is_success());
        db.commit(executed.pending_state)?;
        // Restore the sender's pre-index balance. Its nonce write must survive.
        db.adjust_balance(sender, U256::from(35), true)?;
        db.adjust_balance(recipient, U256::from(5), true)?;
        let bal = BlockAccessList::from(db.access);
        let index = BlockAccessIndex::new(1);
        let from = bal.iter().find(|a| a.address == sender).unwrap();
        assert!(from.balance_changes.is_empty());
        assert_eq!(from.nonce_changes, [NonceChange::new(index, 1)]);
        let to = bal.iter().find(|a| a.address == recipient).unwrap();
        assert_eq!(
            to.balance_changes,
            [BalanceChange::new(index, U256::from(30))]
        );
        Ok(())
    }

    #[test]
    fn amsterdam_selfdestruct_preserves_value() -> Result<()> {
        use alloy_consensus::{TxLegacy, transaction::Recovered};
        let mut db = role_state()?;
        let sender = Address::with_last_byte(123);
        let target = sender.create(0);
        let value = U256::from(1234);
        // The constructor self-destructs to its own address.
        let tx = Recovered::new_unchecked(
            evm2::ethereum::TxEnvelope::Legacy(TxLegacy {
                gas_limit: 1_000_000,
                value,
                to: alloy_primitives::TxKind::Create,
                input: Bytes::from_static(&[0x30, 0xff]),
                ..Default::default()
            }),
            sender,
        );
        let result = crate::evm(&mut db, evm2::SpecId::AMSTERDAM, 1, BlockEnv::default())
            .transact(&tx)?
            .detach();
        assert!(result.result.is_success());
        db.commit(result.pending_state)?;
        let retained = db.account(target)?.context("funded account disappeared")?;
        assert_eq!(retained.balance, value);
        assert_eq!(retained.code_hash, KECCAK_EMPTY);
        assert_eq!(retained.nonce, 0);
        Ok(())
    }

    #[test]
    fn tip_distribution_checks_backing_and_recipient_overflow() -> Result<()> {
        let escrow = Address::with_last_byte(1);
        let vault = Address::with_last_byte(2);
        let coinbase = Address::with_last_byte(3);
        let wei = |amount: u64| U256::from(amount);
        let funded = |initial| -> Result<State> {
            let mut trie = EthTrie::new(Arc::new(MemoryDB::new(false)));
            let key = keccak256(escrow);
            let account = alloy_trie::TrieAccount {
                balance: wei(initial),
                ..Default::default()
            };
            trie.insert(key.as_slice(), &alloy_rlp::encode(account))?;
            let root = trie.root_hash()?;
            let proof = trie
                .get_proof(key.as_slice())?
                .into_iter()
                .map(Bytes::from)
                .collect();
            State::open(root, proof, vec![])
        };
        let mut db = funded(50)?;
        distribute_key_reveal_tip(&mut db, escrow, coinbase, wei(7))?;
        assert_eq!(db.account(escrow)?.unwrap().balance, wei(43));
        assert_eq!(db.account(coinbase)?.unwrap().balance, wei(7));
        distribute_key_reveal_tip(&mut db, escrow, escrow, wei(7))?;
        assert_eq!(db.account(escrow)?.unwrap().balance, wei(43));
        assert!(distribute_key_reveal_tip(&mut db, escrow, escrow, wei(44)).is_err());
        db.adjust_balance(vault, U256::MAX, true)?;
        assert!(distribute_key_reveal_tip(&mut db, escrow, vault, wei(1)).is_err());
        assert_eq!(db.account(escrow)?.unwrap().balance, wei(43));
        assert_eq!(db.account(vault)?.unwrap().balance, U256::MAX);
        Ok(())
    }
}

#[derive(alloy_rlp::RlpDecodable)]
struct ExtWitness {
    headers: Vec<Header>,
    codes: Vec<Bytes>,
    nodes: Vec<Bytes>,
    _keys: Vec<Bytes>,
}

pub(super) struct ParentExecution {
    pub(super) header: Header,
    ancestors: std::collections::BTreeMap<u64, B256>,
    codes: Vec<Bytes>,
    nodes: Vec<Bytes>,
}

impl ParentExecution {
    pub(super) fn open(raw: &[u8], parent_hash: B256, parent_number: u64) -> Result<Self> {
        let witness: ExtWitness = decode_exact(raw).context("invalid geth execution witness")?;
        let (header, ancestors) =
            authenticate_headers(witness.headers, parent_hash, parent_number)?;
        Ok(Self {
            header,
            ancestors,
            codes: witness.codes,
            nodes: witness.nodes,
        })
    }
}

pub(super) fn authenticate_headers(
    mut headers: Vec<Header>,
    parent_hash: B256,
    parent_number: u64,
) -> Result<(Header, std::collections::BTreeMap<u64, B256>)> {
    // geth FromExtWitness orders headers by height before checking their parent links.
    headers.sort_unstable_by_key(|h| h.number);
    let header = headers.pop().context("missing execution parent header")?;
    ensure!(
        header.mix_hash == B256::ZERO
            && header.hash_slow() == parent_hash
            && header.number == parent_number,
        "execution parent mismatch"
    );
    let mut ancestors = std::collections::BTreeMap::from([(parent_number, parent_hash)]);
    let mut expected_hash = header.parent_hash;
    let mut number = parent_number;
    for ancestor in headers.into_iter().rev() {
        number = number.checked_sub(1).context("ancestor before genesis")?;
        ensure!(
            ancestor.mix_hash == B256::ZERO
                && ancestor.number == number
                && ancestor.hash_slow() == expected_hash,
            "ancestor chain mismatch"
        );
        ancestors.insert(number, expected_hash);
        expected_hash = ancestor.parent_hash;
    }
    Ok((header, ancestors))
}
