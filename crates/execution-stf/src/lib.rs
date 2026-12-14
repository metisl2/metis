//! Authenticated EL transaction interval for Amsterdam wallet and resource proofs.
pub mod normal;
pub mod origin;
pub mod replay;

use alloy_consensus::{Receipt, Transaction, TxEnvelope, transaction::SignerRecoverable};
use alloy_eips::eip2718::{Decodable2718, Typed2718};
use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use alloy_rlp::{Encodable, decode_exact, encode};
use alloy_trie::{EMPTY_ROOT_HASH, KECCAK_EMPTY, TrieAccount};
use anyhow::{Context as _, Result, ensure};
use eth_trie::{DB, EthTrie, MemoryDB, Trie};
use revm::{
    Context, Database, ExecuteEvm, MainBuilder, MainContext,
    bytecode::Bytecode,
    context::{BlockEnv, TxEnv},
    database_interface::ErasedError,
    primitives::hardfork::SpecId,
    state::AccountInfo,
};
use serde::{Deserialize, Serialize};
use std::{collections::BTreeMap, sync::Arc};

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Environment {
    pub pre_root: B256,
    #[serde(flatten)]
    pub block: BlockEnvironment,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct BlockEnvironment {
    pub profile: B256,
    #[serde(rename = "ChainID")]
    pub chain_id: u64,
    pub number: u64,
    pub slot: u64,
    pub timestamp: u64,
    pub gas_limit: u64,
    pub base_fee: u64,
    pub excess_blob_gas: u64,
    #[serde(rename = "DAPrice")]
    pub da_price: u64,
    pub coinbase: Address,
    pub treasury: Address,
    #[serde(rename = "OperationsVault")]
    pub operations_vault: Address,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Public {
    #[serde(flatten)]
    pub environment: Environment,
    pub post_root: B256,
    pub results: Vec<TransactionResult>,
    pub execution_gas: u64,
    pub state_gas: u64,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct TransactionResult {
    pub post_root: B256,
    #[serde(flatten)]
    pub receipt: TransactionReceipt,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct TransactionReceipt {
    pub tx_hash: B256,
    pub receipt_hash: B256,
    pub success: bool,
    pub gas_used: u64,
    pub cumulative_gas_used: u64,
}

#[derive(Clone, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Interval {
    pub public: Public,
    #[serde(flatten)]
    pub witness: Witness,
}

#[derive(Clone, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Witness {
    pub headers: Vec<Bytes>,
    pub transactions: Vec<Bytes>,
    pub nodes: Vec<Bytes>,
    pub codes: Vec<Bytes>,
}

#[derive(Default)]
struct AccountUpdate {
    account: TrieAccount,
    slots: BTreeMap<U256, SlotUpdate>,
}

struct SlotUpdate {
    original: U256,
    current: U256,
}

impl AccountUpdate {
    fn set_storage(&mut self, key: U256, original: U256, current: U256) {
        let slot = self
            .slots
            .entry(key)
            .or_insert(SlotUpdate { original, current });
        if slot.original == current {
            self.slots.remove(&key);
        } else {
            slot.current = current;
        }
    }
}

struct State {
    root: B256,
    updates: BTreeMap<Address, Option<AccountUpdate>>,
    nodes: Arc<MemoryDB>,
    accounts: EthTrie<MemoryDB>,
    codes: BTreeMap<B256, Bytes>,
    ancestors: BTreeMap<u64, B256>,
    genesis_number: u64,
    access: revm::state::bal::Bal,
    initial_info: BTreeMap<Address, AccountInfo>,
    initial_slots: BTreeMap<(Address, U256), U256>,
    access_index: revm::state::bal::BlockAccessIndex,
}
impl State {
    fn open(root: B256, witness: Vec<Bytes>, codes: Vec<Bytes>) -> Result<Self> {
        let nodes = Arc::new(MemoryDB::new(false));
        for node in witness {
            nodes.insert(keccak256(&node).as_slice(), node.to_vec())?;
        }
        Ok(Self {
            root,
            updates: BTreeMap::new(),
            ancestors: BTreeMap::new(),
            genesis_number: 0,
            access: Default::default(),
            initial_info: Default::default(),
            initial_slots: Default::default(),
            access_index: Default::default(),
            accounts: EthTrie::from(nodes.clone(), root)?,
            nodes,
            codes: codes
                .into_iter()
                .map(|code| (keccak256(&code), code))
                .collect(),
        })
    }

    fn next_access_index(&mut self) {
        self.access_index.increment();
        self.initial_info.clear();
        self.initial_slots.clear();
    }

    fn storage_trie(&self, root: B256) -> Result<EthTrie<MemoryDB>> {
        if root == EMPTY_ROOT_HASH {
            return Ok(EthTrie::new(self.nodes.clone()));
        }
        Ok(EthTrie::from(self.nodes.clone(), root)?)
    }
    fn account(&self, addr: Address) -> Result<Option<TrieAccount>> {
        if let Some(update) = self.updates.get(&addr) {
            return Ok(update.as_ref().map(|update| update.account));
        }
        self.parent_account(addr)
    }

    fn parent_account(&self, addr: Address) -> Result<Option<TrieAccount>> {
        self.accounts
            .get(keccak256(addr).as_slice())?
            .map(decode_exact)
            .transpose()
            .map_err(Into::into)
    }
    fn put(&mut self, addr: Address, account: TrieAccount) -> &mut AccountUpdate {
        let update = self
            .updates
            .entry(addr)
            .or_default()
            .get_or_insert_default();
        update.account = account;
        update
    }

    fn storage_value(&self, slot: U256, root: B256) -> Result<U256> {
        let value = self
            .storage_trie(root)?
            .get(keccak256(slot.to_be_bytes::<32>()).as_slice())?;
        Ok(value.map(decode_exact).transpose()?.unwrap_or_default())
    }

    // Materialize cumulative updates against the authenticated start trie.
    // Long-lived reads continue to use the overlay and the same base root.
    fn materialize(&self) -> Result<EthTrie<MemoryDB>> {
        let mut accounts = EthTrie::from(self.nodes.clone(), self.root)?;
        for (&addr, update) in &self.updates {
            let Some(update) = update else { continue };
            let mut account = update.account;
            if !update.slots.is_empty() {
                let mut storage = self.storage_trie(account.storage_root)?;
                for (&key, slot) in update
                    .slots
                    .iter()
                    .filter(|(_, slot)| !slot.current.is_zero())
                {
                    storage.insert(
                        keccak256(key.to_be_bytes::<32>()).as_slice(),
                        &encode(slot.current),
                    )?;
                }
                for (&key, _) in update
                    .slots
                    .iter()
                    .filter(|(_, slot)| slot.current.is_zero())
                {
                    storage.remove(keccak256(key.to_be_bytes::<32>()).as_slice())?;
                }
                account.storage_root = storage.root_hash()?;
            }
            accounts.insert(keccak256(addr).as_slice(), &encode(account))?;
        }
        for (&addr, _) in self.updates.iter().filter(|(_, update)| update.is_none()) {
            if self.parent_account(addr)?.is_some() {
                accounts.remove(keccak256(addr).as_slice())?;
            }
        }
        Ok(accounts)
    }

    fn adjust_balance(&mut self, addr: Address, amount: U256, credit: bool) -> Result<()> {
        let mut acc = self.account(addr)?.unwrap_or_default();
        if amount.is_zero() {
            return Ok(());
        }
        let before = self
            .initial_info
            .entry(addr)
            .or_insert_with(|| AccountInfo {
                balance: acc.balance,
                nonce: acc.nonce,
                code_hash: acc.code_hash,
                ..Default::default()
            })
            .balance;
        acc.balance = if credit {
            acc.balance.checked_add(amount)
        } else {
            acc.balance.checked_sub(amount)
        }
        .context("invalid fee balance")?;
        self.access
            .accounts
            .entry(addr)
            .or_default()
            .balance_update(self.access_index, &before, acc.balance);
        self.put(addr, acc);
        Ok(())
    }
    fn commit(&mut self, updates: revm::state::EvmState) -> Result<()> {
        for (addr, changed) in updates {
            let start = self
                .initial_info
                .entry(addr)
                .or_insert_with(|| changed.original_info());
            let a = self.access.accounts.entry(addr).or_default();
            let dead = changed.is_selfdestructed();
            let empty = AccountInfo::default();
            let current = if dead { &empty } else { &changed.info };
            a.account_info.update(self.access_index, start, current);
            for (slot, value) in &changed.storage {
                let initial = self
                    .initial_slots
                    .entry((addr, *slot))
                    .or_insert(value.original_value);
                a.storage.storage.entry(*slot).or_default().update(
                    self.access_index,
                    initial,
                    if dead {
                        U256::ZERO
                    } else {
                        value.present_value
                    },
                );
            }
            if !changed.is_touched() {
                continue;
            }
            if changed.is_selfdestructed() {
                // Amsterdam EIP-8246 clears code and keeps all remaining value,
                // including credits after SELFDESTRUCT. Only zero can be deleted
                // by the finalized journal, so X in the supply equation is zero.
                ensure!(
                    changed.info.balance.is_zero(),
                    "Amsterdam deleted a funded account"
                );
                self.updates.insert(addr, None);
                continue;
            }
            let mut acc = self.account(addr)?.unwrap_or_default();
            acc.balance = changed.info.balance;
            acc.nonce = changed.info.nonce;
            if changed.is_created() {
                acc.storage_root = EMPTY_ROOT_HASH;
            }
            if changed.info.code_hash != acc.code_hash {
                if changed.info.code_hash != KECCAK_EMPTY {
                    let code = changed
                        .info
                        .code
                        .as_ref()
                        .context("missing changed code")?
                        .original_bytes();
                    ensure!(
                        keccak256(&code) == changed.info.code_hash,
                        "changed code hash mismatch"
                    );
                    self.codes.insert(changed.info.code_hash, code);
                }
                acc.code_hash = changed.info.code_hash;
            }
            if changed.is_created() {
                self.updates.remove(&addr);
            }
            if acc.code_hash == KECCAK_EMPTY && acc.nonce == 0 && acc.balance.is_zero() {
                self.updates.insert(addr, None);
            } else {
                let update = self.put(addr, acc);
                for (&key, slot) in changed.changed_storage_slots() {
                    update.set_storage(key, slot.original_value, slot.present_value);
                }
            }
        }
        Ok(())
    }
}
impl Database for State {
    type Error = ErasedError;
    fn basic(&mut self, addr: Address) -> Result<Option<AccountInfo>, Self::Error> {
        Ok(self
            .account(addr)
            .map_err(db_error)?
            .map(|acc| AccountInfo {
                balance: acc.balance,
                nonce: acc.nonce,
                code_hash: acc.code_hash,
                code: None,
                ..Default::default()
            }))
    }
    fn storage(&mut self, addr: Address, slot: U256) -> Result<U256, Self::Error> {
        if let Some(update) = self.updates.get(&addr) {
            let Some(update) = update else {
                return Ok(U256::ZERO);
            };
            if let Some(value) = update.slots.get(&slot) {
                return Ok(value.current);
            }
        }
        let root = self
            .account(addr)
            .map_err(db_error)?
            .unwrap_or_default()
            .storage_root;
        self.storage_value(slot, root).map_err(db_error)
    }
    fn code_by_hash(&mut self, hash: B256) -> Result<Bytecode, Self::Error> {
        if hash == KECCAK_EMPTY {
            return Ok(Bytecode::default());
        }
        let code = self
            .codes
            .get(&hash)
            .context("missing contract code")
            .map_err(db_error)?;
        Bytecode::new_raw_checked(code.clone()).map_err(ErasedError::new)
    }
    fn block_hash(&mut self, number: u64) -> Result<B256, Self::Error> {
        if number < self.genesis_number {
            return Ok(B256::ZERO);
        }
        self.ancestors
            .get(&number)
            .copied()
            .context("missing BLOCKHASH ancestor")
            .map_err(db_error)
    }
}
fn db_error(e: anyhow::Error) -> ErasedError {
    ErasedError::new(std::io::Error::other(e))
}

#[derive(Deserialize)]
struct Profile {
    #[serde(rename = "ExecutionConfig")]
    execution_config: metis_protocol::execution_config::ExecutionConfig,
    #[serde(rename = "AuthenticationVersion")]
    auth_version: B256,
    #[serde(rename = "BlockIDDomain")]
    block_id_domain: B256,
    #[serde(rename = "ProtocolProfileID")]
    protocol: B256,
    #[serde(rename = "ExecutionProfileID")]
    id: B256,
    #[serde(rename = "HubCodeHashes")]
    hub_hashes: [B256; 3],
    #[serde(rename = "DepositEscrowCodeHash")]
    deposit_escrow_hash: B256,
    #[serde(rename = "SystemAddresses")]
    addresses: BTreeMap<String, Address>,
}

impl Profile {
    fn profiles_at(&self, upgrades: [u64; 2], height: u64) -> (B256, B256) {
        let stage = upgrades.partition_point(|h| *h <= height);
        if stage == self.hub_hashes.len() - 1 {
            return (self.protocol, self.id);
        }
        let id = |base: B256| keccak256([base.0, self.hub_hashes[stage].0].concat());
        (id(self.protocol), id(self.id))
    }

    fn spec_id(&self) -> Result<SpecId> {
        ensure!(
            self.execution_config.is_amsterdam_at_genesis(),
            "unsupported EVM configuration"
        );
        Ok(SpecId::AMSTERDAM)
    }
}

/// The caller authenticates the post-BeginNormal root and the block's parent
/// independently of the interval provider.
pub struct IntervalAnchor {
    pub genesis_number: u64,
    pub pre_root: B256,
    pub parent_hash: B256,
    pub execution_profile: B256,
}

/// Replay the supplied environment and transactions from the authenticated anchor.
/// A historical claim must also bind the public block environment and ordered
/// transaction hashes to the independently authenticated execution record.
pub fn execute(anchor: IntervalAnchor, environment: Environment, input: Witness) -> Result<Public> {
    ensure!(
        environment.pre_root == anchor.pre_root
            && environment.block.profile == anchor.execution_profile,
        "interval anchor mismatch"
    );
    let headers = input
        .headers
        .iter()
        .map(decode_exact)
        .collect::<alloy_rlp::Result<_>>()?;
    let parent_number = environment
        .block
        .number
        .checked_sub(1)
        .context("interval before genesis")?;
    let (_, ancestors) = normal::authenticate_headers(headers, anchor.parent_hash, parent_number)?;
    ensure!(
        ancestors
            .keys()
            .next()
            .is_some_and(|&number| number >= anchor.genesis_number),
        "interval ancestor before genesis"
    );
    let mut db = State::open(anchor.pre_root, input.nodes, input.codes)?;
    db.ancestors = ancestors;
    db.genesis_number = anchor.genesis_number;
    execute_prefix(environment, &input.transactions, &mut db)
}

fn execute_prefix(p: Environment, transactions: &[Bytes], db: &mut State) -> Result<Public> {
    let profile: Profile = serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
    ensure!(
        (p.block.profile == profile.id
            || profile.hub_hashes[..2]
                .iter()
                .any(|hash| { p.block.profile == keccak256([profile.id.0, hash.0].concat()) }))
            && p.block.operations_vault == profile.addresses["L2OperationsVault"]
            && p.block.treasury == profile.addresses["L2Treasury"],
        "unsupported execution profile"
    );
    ensure!(p.block.excess_blob_gas == 0, "unsupported blob environment");
    ensure!(!transactions.is_empty(), "empty transaction prefix");
    let spec_id = profile.spec_id()?;
    let mut meter = TransactionMeter::default();
    let mut post_root = p.pre_root;
    let mut results = Vec::with_capacity(transactions.len());
    for transaction in transactions {
        let (_, _, receipt) = execute_transaction(&p.block, spec_id, &mut meter, transaction, db)?;
        post_root = db.materialize()?.root_hash()?;
        results.push(TransactionResult { post_root, receipt });
    }
    Ok(Public {
        environment: p,
        post_root,
        results,
        execution_gas: meter.execution_gas,
        state_gas: meter.state_gas,
    })
}

#[derive(Default)]
struct TransactionMeter {
    execution_gas: u64,
    state_gas: u64,
    cumulative_gas_used: u64,
}

impl TransactionMeter {
    fn check_reservation(&self, block_limit: u64, gas_limit: u64) -> Result<()> {
        // Amsterdam caps total gas separately from the EIP-7825 execution budget.
        ensure!(
            u32::try_from(gas_limit).is_ok(),
            "transaction total gas limit exceeded"
        );
        let execution = gas_limit.min(revm::primitives::eip7825::TX_GAS_LIMIT_CAP);
        ensure!(
            execution <= block_limit - self.execution_gas
                && gas_limit <= block_limit - self.state_gas,
            "block gas limit reached"
        );
        Ok(())
    }
}

fn execute_transaction(
    p: &BlockEnvironment,
    spec_id: SpecId,
    meter: &mut TransactionMeter,
    transaction: &Bytes,
    db: &mut State,
) -> Result<(Bytes, alloy_primitives::Bloom, TransactionReceipt)> {
    let envelope = TxEnvelope::decode_2718_exact(transaction)?;
    let sender = SignerRecoverable::recover_signer(&envelope)?;
    let tx = &envelope;
    let tx_type = tx.ty();
    meter.check_reservation(p.gas_limit, tx.gas_limit())?;
    let tx_hash = keccak256(transaction);
    let da = U256::from(metis_da_fees::meter_envelope(&envelope)?) * U256::from(p.da_price);
    db.adjust_balance(sender, da, false)?;
    db.adjust_balance(p.operations_vault, da, true)?;
    let block = BlockEnv {
        number: U256::from(p.number),
        beneficiary: p.coinbase,
        timestamp: U256::from(p.timestamp),
        gas_limit: p.gas_limit,
        basefee: p.base_fee,
        prevrandao: Some(B256::ZERO),
        slot_num: p.slot,
        ..Default::default()
    };
    let mut user = TxEnv {
        tx_type,
        caller: sender,
        gas_limit: tx.gas_limit(),
        gas_price: tx.max_fee_per_gas(),
        kind: tx.kind(),
        value: tx.value(),
        data: tx.input().clone(),
        nonce: tx.nonce(),
        chain_id: tx.chain_id(),
        gas_priority_fee: tx.max_priority_fee_per_gas(),
        access_list: tx.access_list().cloned().unwrap_or_default(),
        ..Default::default()
    };
    if let Some(auth) = tx.authorization_list() {
        user.set_signed_authorization(auth.to_vec());
    }
    let ctx = Context::mainnet()
        .modify_cfg_chained(|cfg| {
            cfg.set_spec_and_mainnet_gas_params(spec_id);
            cfg.chain_id = p.chain_id;
        })
        .with_block(block)
        .with_db(&mut *db);
    let result = ctx.build_mainnet().transact(user)?;
    let success = result.result.is_success();
    let gas_used = result.result.tx_gas_used();
    meter.execution_gas = meter
        .execution_gas
        .checked_add(result.result.gas().block_regular_gas_used())
        .context("execution gas overflow")?;
    meter.state_gas = meter
        .state_gas
        .checked_add(result.result.gas().block_state_gas_used())
        .context("state gas overflow")?;
    ensure!(
        meter.execution_gas.max(meter.state_gas) <= p.gas_limit,
        "block gas limit reached"
    );
    meter.cumulative_gas_used = meter
        .cumulative_gas_used
        .checked_add(gas_used)
        .context("receipt gas overflow")?;
    let cumulative_gas_used = meter.cumulative_gas_used;
    let receipt = Receipt {
        status: success.into(),
        cumulative_gas_used,
        logs: result.result.into_logs(),
    }
    .with_bloom();
    let mut encoded = Vec::new();
    if tx_type != 0 {
        encoded.push(tx_type);
    }
    receipt.encode(&mut encoded);
    let receipt_hash = keccak256(&encoded);
    db.commit(result.state)?;
    db.adjust_balance(
        p.treasury,
        U256::from(gas_used) * U256::from(p.base_fee),
        true,
    )?;
    let result = TransactionReceipt {
        success,
        cumulative_gas_used,
        tx_hash,
        receipt_hash,
        gas_used,
    };
    Ok((encoded.into(), receipt.logs_bloom, result))
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloy_eips::eip2718::EIP1559_TX_TYPE_ID;
    use alloy_primitives::{Log, address};

    const VECTOR: &str = include_str!("../../../spec/testvectors/wallet-interval/interval.json");
    fn wallet() -> Interval {
        serde_json::from_str(VECTOR).unwrap()
    }

    fn execute_vector(environment: Environment, witness: Witness) -> Result<Public> {
        let parent: alloy_consensus::Header = decode_exact(&witness.headers[0])?;
        execute(
            IntervalAnchor {
                genesis_number: 0,
                pre_root: environment.pre_root,
                parent_hash: parent.hash_slow(),
                execution_profile: environment.block.profile,
            },
            environment,
            witness,
        )
    }

    #[test]
    fn partial_witness_replaces_leaves_before_pruning() -> Result<()> {
        use revm::state::{Account, EvmState, EvmStorageSlot};

        let db = Arc::new(MemoryDB::new(false));
        let mut storage = EthTrie::new(db.clone());
        let mut change = Account::default();
        change.mark_touch();
        change.info.nonce = 1;
        for slot in [U256::ZERO, U256::from(1)] {
            change.storage.insert(slot, EvmStorageSlot::default());
        }
        // Assign updates after choosing map order so the old one-pass commit always deletes first.
        let keys: Vec<_> = change.storage.keys().copied().collect();
        let old = keccak256(keys[0].to_be_bytes::<32>());
        let new = keccak256(keys[1].to_be_bytes::<32>());
        let sibling = keccak256(U256::from(2).to_be_bytes::<32>());
        change.storage.insert(
            keys[0],
            EvmStorageSlot::new_changed(U256::from(1), U256::ZERO, Default::default()),
        );
        change.storage.insert(
            keys[1],
            EvmStorageSlot::new_changed(U256::ZERO, U256::from(1), Default::default()),
        );
        for key in [old, sibling] {
            storage.insert(key.as_slice(), &encode(U256::from(1)))?;
        }
        let mut updates = EvmState::default();
        for byte in [1, 2] {
            updates.insert(Address::repeat_byte(byte), Account::default());
        }
        let addrs: Vec<_> = updates.keys().copied().collect();
        let [removed, created] = [addrs[0], addrs[1]];
        let survivor = Address::repeat_byte(3);
        let mut removed_account = Account::default();
        removed_account.mark_touch();
        removed_account.mark_selfdestruct();
        updates.insert(removed, removed_account);
        let mut created_account = Account::default();
        created_account.mark_touch();
        created_account.info.nonce = 1;
        updates.insert(created, created_account);
        let mut accounts = EthTrie::new(db);
        let mut record = TrieAccount {
            nonce: 1,
            storage_root: storage.root_hash()?,
            ..Default::default()
        };
        for addr in [survivor, removed] {
            accounts.insert(keccak256(addr).as_slice(), &encode(record))?;
        }
        let root = accounts.root_hash()?;
        let account_proof = accounts.get_proof(keccak256(removed).as_slice())?;
        let storage_proof = storage.get_proof(old.as_slice())?;
        let mut partial = State::open(
            root,
            account_proof.into_iter().map(Bytes::from).collect(),
            vec![],
        )?;
        partial.commit(updates)?;
        accounts.insert(
            keccak256(created).as_slice(),
            &encode(TrieAccount {
                nonce: 1,
                ..Default::default()
            }),
        )?;
        accounts.remove(keccak256(removed).as_slice())?;
        assert_eq!(partial.materialize()?.root_hash()?, accounts.root_hash()?);

        // Only the replaced storage path is available. Accessing the survivor account is now necessary.
        let mut proof = accounts.get_proof(keccak256(survivor).as_slice())?;
        proof.extend(storage_proof);
        let mut partial = State::open(
            accounts.root_hash()?,
            proof.into_iter().map(Bytes::from).collect(),
            vec![],
        )?;
        partial.commit([(survivor, change)].into_iter().collect())?;
        storage.insert(new.as_slice(), &encode(U256::from(1)))?;
        storage.remove(old.as_slice())?;
        record.storage_root = storage.root_hash()?;
        accounts.insert(keccak256(survivor).as_slice(), &encode(record))?;
        assert_eq!(partial.materialize()?.root_hash()?, accounts.root_hash()?);
        Ok(())
    }

    #[test]
    fn exported_public_values_match_the_interval() -> Result<()> {
        let vectors =
            std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors");
        for name in [
            "wallet-interval",
            "full-block-interval",
            "state-block-interval",
        ] {
            let dir = vectors.join(name);
            let input: Interval =
                serde_json::from_slice(&std::fs::read(dir.join("interval.json"))?)?;
            let expected: Public =
                serde_json::from_slice(&std::fs::read(dir.join("public.json"))?)?;
            assert_eq!(input.public, expected);
        }
        Ok(())
    }

    #[derive(Deserialize)]
    #[serde(rename_all = "PascalCase")]
    struct Audit {
        before: BTreeMap<Address, U256>,
        after: BTreeMap<Address, U256>,
        receipt: Bytes,
    }

    const FULL: &str = include_str!("../../../spec/testvectors/full-block-interval/interval.json");

    #[test]
    fn full_block_failed_receipts_and_fees() -> Result<()> {
        let input: Interval = serde_json::from_str(FULL)?;
        let oracle: serde_json::Value = serde_json::from_str(FULL)?;
        let audits: Vec<Audit> = serde_json::from_value(oracle["Audit"].clone())?;
        let p = &input.public.environment;
        assert_eq!(p.block.da_price, 18_209);
        let sender = address!("6813eb9362372eef6200f3b1dbc3f819671cba69");
        let gas_limits = [16_777_216, 16_777_216, 16_777_216, 9_668_352];
        assert_eq!(input.witness.transactions.len(), gas_limits.len());
        let mut total = 0;
        for (i, gas) in gas_limits.into_iter().enumerate() {
            let mut db = State::open(
                p.pre_root,
                input.witness.nodes.clone(),
                input.witness.codes.clone(),
            )?;
            let got = execute_prefix(p.clone(), &input.witness.transactions[..=i], &mut db)?;
            total += gas;
            assert_eq!(got.results, input.public.results[..=i]);
            assert_eq!((got.execution_gas, got.state_gas), (total, 0));
            let r = &got.results[i];
            assert!(!r.receipt.success);
            assert_eq!(
                (r.receipt.gas_used, r.receipt.cumulative_gas_used),
                (gas, total)
            );
            let mut encoded = vec![EIP1559_TX_TYPE_ID];
            Receipt::<Log> {
                status: false.into(),
                cumulative_gas_used: total,
                logs: vec![],
            }
            .with_bloom()
            .encode(&mut encoded);
            let audit = &audits[i];
            assert_eq!(audit.receipt.as_ref(), encoded);
            assert_eq!(r.receipt.receipt_hash, keccak256(encoded));
            if i > 0 {
                assert_eq!(audits[i - 1].after, audit.before);
            }
            let da = U256::from(128 * p.block.da_price);
            let base = U256::from(gas) * U256::from(p.block.base_fee);
            let tip = U256::from(gas);
            for (addr, expected) in [
                (sender, audit.before[&sender] - base - tip - da),
                (p.block.coinbase, audit.before[&p.block.coinbase] + tip),
                (p.block.treasury, audit.before[&p.block.treasury] + base),
                (
                    p.block.operations_vault,
                    audit.before[&p.block.operations_vault] + da,
                ),
            ] {
                assert_eq!(db.account(addr)?.unwrap_or_default().balance, expected);
                assert_eq!(audit.after[&addr], expected);
            }
        }
        assert_eq!(execute_vector(p.clone(), input.witness)?, input.public);
        Ok(())
    }

    #[test]
    fn full_block_rejects_over_budget_and_missing_witness() -> Result<()> {
        let input: Interval = serde_json::from_str(FULL)?;
        let mut over = input.clone();
        *over.witness.transactions.last_mut().unwrap() =
            include_str!("../../../spec/testvectors/full-block-interval/over-budget.hex")
                .trim()
                .parse()?;
        let err = execute_vector(over.public.environment, over.witness).unwrap_err();
        assert_eq!(err.to_string(), "block gas limit reached");
        let mut missing = input.witness;
        missing
            .nodes
            .retain(|n| keccak256(n) != input.public.environment.pre_root);
        assert!(execute_vector(input.public.environment, missing).is_err());
        Ok(())
    }

    #[test]
    fn state_bound_creation_and_signed_reservation() -> Result<()> {
        let input: Interval = serde_json::from_str(include_str!(
            "../../../spec/testvectors/state-block-interval/interval.json"
        ))?;
        let p = &input.public.environment;
        let mut db = State::open(
            p.pre_root,
            input.witness.nodes.clone(),
            input.witness.codes.clone(),
        )?;
        let deploy = TxEnvelope::decode_2718_exact(&input.witness.transactions[0])?;
        let sender = SignerRecoverable::recover_signer(&deploy)?;
        let TxEnvelope::Eip1559(signed) = deploy else {
            panic!("expected type 2")
        };
        let contract = sender.create(signed.tx().nonce);
        assert_eq!(db.account(contract)?, None);
        let got = execute_prefix(p.clone(), &input.witness.transactions, &mut db)?;
        assert_eq!(got, input.public);
        assert_eq!((got.execution_gas, got.state_gas), (49_987, 59_960_700));
        assert_eq!(
            (
                got.results[0].receipt.gas_used,
                got.results[1].receipt.cumulative_gas_used
            ),
            (59_998_687, 60_010_687)
        );
        assert!(got.results.iter().all(|r| r.receipt.success));
        let runtime = vec![0; 39_070];
        let acc = db.account(contract)?.unwrap();
        assert_eq!(
            (acc.code_hash, acc.storage_root, acc.nonce),
            (keccak256(&runtime), EMPTY_ROOT_HASH, 1)
        );
        assert_eq!(
            db.code_by_hash(acc.code_hash)?.original_bytes().as_ref(),
            runtime
        );
        let mut over = input.witness;
        over.transactions[1] =
            include_str!("../../../spec/testvectors/state-block-interval/over-budget.hex")
                .trim()
                .parse()?;
        assert_eq!(
            execute_vector(p.clone(), over).unwrap_err().to_string(),
            "block gas limit reached"
        );
        Ok(())
    }

    #[test]
    fn archived_approval_and_fee_transfers() -> Result<()> {
        let input = wallet();
        let p = input.public.environment.clone();
        let mut db = State::open(p.pre_root, input.witness.nodes, input.witness.codes)?;
        let sender = address!("6813eb9362372eef6200f3b1dbc3f819671cba69");
        let token = address!("420000000000000000000000000000000000000a");
        let spender = Address::with_last_byte(1);
        let mapping = |key: B256, base: B256| keccak256([key.0, base.0].concat());
        let owner_slot = mapping(sender.into_word(), U256::from(1).into());
        let slot = mapping(spender.into_word(), owner_slot).into();
        let oracle: serde_json::Value = serde_json::from_str(VECTOR)?;
        let audit: Audit = serde_json::from_value(oracle["Audit"][0].clone())?;
        let addresses = [
            sender,
            p.block.coinbase,
            p.block.treasury,
            p.block.operations_vault,
        ];
        let balances = |db: &State| -> Result<Vec<U256>> {
            addresses
                .into_iter()
                .map(|addr| Ok(db.account(addr)?.unwrap_or_default().balance))
                .collect()
        };
        let before = balances(&db)?;
        assert_eq!(before, addresses.map(|a| audit.before[&a]));
        assert_eq!(db.storage(token, slot)?, U256::ZERO);
        assert_eq!(db.account(sender)?.unwrap().nonce, 1);
        let got = execute_prefix(p.clone(), &input.witness.transactions, &mut db)?;
        assert_eq!(got, input.public);
        assert_eq!(db.storage(token, slot)?, U256::from(17));
        assert_eq!(db.account(sender)?.unwrap().nonce, 2);
        assert_eq!(balances(&db)?, addresses.map(|a| audit.after[&a]));
        let gas_used = 127_586;
        let gas = U256::from(gas_used);
        let base = gas * U256::from(p.block.base_fee);
        let tip = gas * U256::from(1_000_000);
        // The approval transaction consumes 196 DA gas at the price frozen in the block.
        let da = U256::from(196) * U256::from(p.block.da_price);
        assert_eq!(
            balances(&db)?,
            [
                before[0] - base - tip - da,
                before[1] + tip,
                before[2] + base,
                before[3] + da
            ]
        );
        let approval = Log::new(
            token,
            vec![
                keccak256(b"Approval(address,address,uint256)"),
                sender.into_word(),
                spender.into_word(),
            ],
            Bytes::copy_from_slice(&U256::from(17).to_be_bytes::<32>()),
        )
        .unwrap();
        let receipt = Receipt {
            status: true.into(),
            cumulative_gas_used: gas_used,
            logs: vec![approval],
        }
        .with_bloom();
        let mut encoded = vec![EIP1559_TX_TYPE_ID];
        receipt.encode(&mut encoded);
        assert_eq!(encoded.as_slice(), audit.receipt.as_ref());
        assert_eq!(got.results[0].receipt.receipt_hash, keccak256(encoded));
        Ok(())
    }

    #[test]
    fn amsterdam_transaction_limits_above_four_billion_block_gas() -> Result<()> {
        let block_limit = 5_000_000_000;
        let mut meter = TransactionMeter {
            execution_gas: block_limit - 16_777_216,
            ..Default::default()
        };
        meter.check_reservation(block_limit, 4_294_967_295)?;
        let err = meter
            .check_reservation(block_limit, 4_294_967_296)
            .unwrap_err();
        assert_eq!(err.to_string(), "transaction total gas limit exceeded");
        meter.execution_gas += 1;
        let err = meter
            .check_reservation(block_limit, 4_294_967_295)
            .unwrap_err();
        assert_eq!(err.to_string(), "block gas limit reached");
        meter.execution_gas = 0;
        meter.state_gas = block_limit - 4_294_967_295;
        meter.check_reservation(block_limit, 4_294_967_295)?;
        meter.state_gas += 1;
        let err = meter
            .check_reservation(block_limit, 4_294_967_295)
            .unwrap_err();
        assert_eq!(err.to_string(), "block gas limit reached");
        Ok(())
    }

    #[test]
    fn approval_reserves_both_gas_dimensions() -> Result<()> {
        let input = wallet();
        let mut environment = input.public.environment;
        let tx = TxEnvelope::decode_2718_exact(&input.witness.transactions[0])?;
        let TxEnvelope::Eip1559(tx) = tx else {
            unreachable!()
        };
        // After the first approval only the state dimension is short of the next reservation.
        let limit = tx.tx().gas_limit;
        environment.block.gas_limit = limit + input.public.execution_gas;
        assert!(input.public.state_gas > input.public.execution_gas);
        let mut db = State::open(
            environment.pre_root,
            input.witness.nodes,
            input.witness.codes,
        )?;
        let prefix = execute_prefix(environment, &input.witness.transactions, &mut db)?;
        let mut meter = TransactionMeter {
            execution_gas: prefix.execution_gas,
            state_gas: prefix.state_gas,
            cumulative_gas_used: prefix.results[0].receipt.cumulative_gas_used,
        };
        let err = execute_transaction(
            &prefix.environment.block,
            SpecId::AMSTERDAM,
            &mut meter,
            &input.witness.transactions[0],
            &mut db,
        )
        .unwrap_err();
        assert_eq!(err.to_string(), "block gas limit reached");
        Ok(())
    }

    #[test]
    fn execution_requires_authenticated_paths_and_code() {
        let input = wallet();
        let token = address!("420000000000000000000000000000000000000a");
        let db = State::open(
            input.public.environment.pre_root,
            input.witness.nodes.clone(),
            input.witness.codes.clone(),
        )
        .unwrap();
        let storage = db.account(token).unwrap().unwrap().storage_root;
        assert_ne!(storage, EMPTY_ROOT_HASH);
        let sender = address!("6813eb9362372eef6200f3b1dbc3f819671cba69");
        let sender_value = encode(db.account(sender).unwrap().unwrap());
        let sender_leaf = input
            .witness
            .nodes
            .iter()
            .find(|node| node.ends_with(&sender_value))
            .unwrap();
        let sender_leaf = keccak256(sender_leaf);
        assert_ne!(sender_leaf, input.public.environment.pre_root);
        for root in [input.public.environment.pre_root, sender_leaf, storage] {
            let mut missing = input.clone();
            missing.witness.nodes.retain(|node| keccak256(node) != root);
            assert!(missing.witness.nodes.len() < input.witness.nodes.len());
            if root == sender_leaf {
                let mut partial = State::open(
                    missing.public.environment.pre_root,
                    missing.witness.nodes.clone(),
                    missing.witness.codes.clone(),
                )
                .unwrap();
                assert!(partial.account(sender).is_err());
                assert!(partial.adjust_balance(sender, U256::ZERO, false).is_err());
            }
            assert!(execute_vector(missing.public.environment, missing.witness).is_err());
        }
        let mut bad_code = input.clone();
        bad_code.witness.codes = vec![Bytes::from_static(&[0])];
        assert!(
            execute_vector(bad_code.public.environment, bad_code.witness)
                .unwrap_err()
                .to_string()
                .contains("missing contract code")
        );
    }
}

#[cfg(test)]
mod queue;

#[cfg(test)]
mod snapshot;
