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
use alloy_sol_types::{SolCall, sol};
use revm::Database;
use serde::{Deserialize, Serialize};
sol! {
    function resolve(uint64 sequence,address applicant,address recipient,uint64 amount,bool accepted);
    function setKeyRevealDAFee(uint256 fee);
    function resolveKeyRevealFee(uint64 sequence, uint8 action) returns (uint256 daFee, uint256 tip);
}

use alloy_trie::{KECCAK_EMPTY, root::ordered_trie_root_encoded};
use anyhow::{Context as _, Result, ensure};
use eth_trie::Trie;
use metis_protocol::native::{KeyRevealFeeAction, KeyRevealFeeResolution};
use metis_protocol::normal::{Head, WitnessSections};
use revm::context::BlockEnv;
use std::collections::BTreeMap;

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
    pub withdrawals: &'a [Withdrawal],
    /// Bond dispositions in the order derived by the native transition.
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
        withdrawals,
        deposit_outcomes,
        key_reveal_fees,
        key_reveal_bytes,
    } = context;
    ensure!(
        h.hash_slow() == execution_hash,
        "execution header hash mismatch"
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
        a.code_update(
            Default::default(),
            &profile.hub_hashes[from],
            hash,
            revm::bytecode::Bytecode::new_raw_checked(code.clone())?,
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
    let block = BlockEnv {
        number: U256::from(h.number),
        beneficiary: h.beneficiary,
        timestamp: U256::from(h.timestamp),
        gas_limit: h.gas_limit,
        basefee: base_fee,
        prevrandao: Some(h.mix_hash),
        slot_num: slot,
        ..Default::default()
    };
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
                block.clone(),
                chain_id,
                addr,
                Bytes::copy_from_slice(value.as_slice()),
            )?;
        }
    }
    let treasury = profile.addresses["L2Treasury"];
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
        system_call(
            spec_id,
            &mut db,
            block.clone(),
            chain_id,
            origin,
            data.into(),
        )?;
    }
    let escrow = profile.addresses["L2DepositEscrow"];
    let fee_slot = U256::from(1u64);
    db.access
        .accounts
        .entry(escrow)
        .or_default()
        .storage
        .update_reads([fee_slot].into_iter());
    ensure!(
        db.account(escrow)?
            .is_some_and(|account| account.code_hash == profile.deposit_escrow_hash),
        "unapproved deposit escrow runtime"
    );
    let fee = metis_da_fees::key_reveal_fee(U256::from(da_price))
        .context("key reveal DA fee overflow")?;
    if db.storage(escrow, fee_slot)? != fee {
        let (_, _, output) = system_call(
            spec_id,
            &mut db,
            block.clone(),
            chain_id,
            escrow,
            setKeyRevealDAFeeCall { fee }.abi_encode().into(),
        )?;
        ensure!(output.is_empty(), "unexpected key reveal fee setter output");
    }
    ensure!(h.excess_blob_gas == Some(0), "unsupported blob environment");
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
        da_vault: profile.addresses["L2DAFeeVault"],
        random: h.mix_hash,
    };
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
        block.clone(),
        chain_id,
        profile.addresses["L2RequestHub"],
        Bytes::copy_from_slice(&keccak256(b"dequeue()")[..4]),
    )?;
    let items = metis_protocol::hub::decode_prefix(&prefix, upgrades[1])?;
    let mut requests = Requests::default();
    if !items.is_empty() {
        requests.push_request_with_type(metis_protocol::hub::REQUEST_TYPE, prefix.iter().copied());
    }
    let mut deposited = U256::ZERO;
    for (request, accepted) in deposit_outcomes {
        let accepted = *accepted;
        let call = resolveCall {
            sequence: request.sequence,
            applicant: request.applicant,
            recipient: request.recipient,
            amount: request.amount,
            accepted,
        };
        system_call(
            spec_id,
            &mut db,
            block.clone(),
            chain_id,
            escrow,
            call.abi_encode().into(),
        )?;
        if accepted {
            deposited += U256::from(request.amount) * U256::from(GWEI_TO_WEI);
            db.adjust_balance(
                escrow,
                U256::from(request.amount) * U256::from(GWEI_TO_WEI),
                false,
            )?;
        }
    }
    for resolution in key_reveal_fees {
        let call = resolveKeyRevealFeeCall {
            sequence: resolution.sequence,
            action: resolution.action as u8,
        };
        let (_, _, raw) = system_call(
            spec_id,
            &mut db,
            block.clone(),
            chain_id,
            escrow,
            call.abi_encode().into(),
        )?;
        ensure!(raw.len() == 64, "invalid key reveal fee resolution output");
        if resolution.action == KeyRevealFeeAction::Settle {
            let values = resolveKeyRevealFeeCall::abi_decode_returns_validate(&raw)?;
            distribute_key_reveal_fee(
                &mut db,
                escrow,
                environment.da_vault,
                h.beneficiary,
                values.daFee,
                values.tip,
            )?;
        }
    }
    let mut outbox = None;
    if let Some(domain) = outbox_domain {
        let (_, _, raw) = system_call(
            spec_id,
            &mut db,
            block.clone(),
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
    let bal = alloy_eips::eip7928::bal::Bal::from(std::mem::take(&mut db.access).into_alloy_bal());
    let mut before = U256::from(penalty_gwei) * U256::from(GWEI_TO_WEI);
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

fn distribute_key_reveal_fee(
    db: &mut State,
    escrow: Address,
    vault: Address,
    coinbase: Address,
    da_fee: U256,
    tip: U256,
) -> Result<()> {
    let gross = da_fee
        .checked_add(tip)
        .context("key reveal fee amount overflow")?;
    db.access.accounts.entry(escrow).or_default();
    let balance = db.account(escrow)?.unwrap_or_default().balance;
    let after = balance
        .checked_sub(gross)
        .context("insufficient key reveal escrow backing")?;
    let mut balances = BTreeMap::from([(escrow, (balance, after))]);
    for (recipient, credit) in [(vault, da_fee), (coinbase, tip)] {
        if credit.is_zero() {
            continue;
        }
        db.access.accounts.entry(recipient).or_default();
        let (_, after) = match balances.entry(recipient) {
            std::collections::btree_map::Entry::Occupied(e) => e.into_mut(),
            std::collections::btree_map::Entry::Vacant(e) => {
                let before = db.account(recipient)?.unwrap_or_default().balance;
                e.insert((before, before))
            }
        };
        *after = after
            .checked_add(credit)
            .context("key reveal fee recipient balance overflow")?;
    }
    for (address, (before, after)) in balances {
        if after > before {
            db.adjust_balance(address, after - before, true)?;
        } else if before > after {
            db.adjust_balance(address, before - after, false)?;
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use eth_trie::{EthTrie, MemoryDB};
    use std::sync::Arc;

    #[test]
    fn fee_distribution_validates_gross_and_applies_net_balances() -> Result<()> {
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
        for (vault, coinbase, initial, expected) in [
            (
                vault,
                coinbase,
                50,
                [(escrow, 38), (vault, 5), (coinbase, 7)],
            ),
            (vault, vault, 50, [(escrow, 38), (vault, 12), (coinbase, 0)]),
            (vault, escrow, 50, [(escrow, 45), (vault, 5), (coinbase, 0)]),
            (
                escrow,
                escrow,
                50,
                [(escrow, 50), (vault, 0), (coinbase, 0)],
            ),
        ] {
            let mut db = funded(initial)?;
            distribute_key_reveal_fee(&mut db, escrow, vault, coinbase, wei(5), wei(7))?;
            for (addr, expected) in expected {
                assert_eq!(db.account(addr)?.unwrap_or_default().balance, wei(expected));
            }
        }
        let mut db = funded(11)?;
        assert!(distribute_key_reveal_fee(&mut db, escrow, vault, escrow, wei(5), wei(7)).is_err());
        assert_eq!(db.account(escrow)?.unwrap().balance, wei(11));
        assert!(db.account(vault)?.is_none());
        db.adjust_balance(coinbase, U256::MAX, true)?;
        assert!(
            distribute_key_reveal_fee(&mut db, escrow, vault, coinbase, wei(5), wei(1)).is_err()
        );
        assert_eq!(db.account(escrow)?.unwrap().balance, wei(11));
        assert!(db.account(vault)?.is_none());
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
        header.hash_slow() == parent_hash && header.number == parent_number,
        "execution parent mismatch"
    );
    let mut ancestors = std::collections::BTreeMap::from([(parent_number, parent_hash)]);
    let mut expected_hash = header.parent_hash;
    let mut number = parent_number;
    for ancestor in headers.into_iter().rev() {
        number = number.checked_sub(1).context("ancestor before genesis")?;
        ensure!(
            ancestor.number == number && ancestor.hash_slow() == expected_hash,
            "ancestor chain mismatch"
        );
        ancestors.insert(number, expected_hash);
        expected_hash = ancestor.parent_hash;
    }
    Ok((header, ancestors))
}
