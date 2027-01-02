//! Authenticated EL transaction interval for Amsterdam wallet and resource proofs.
mod admission;
pub mod normal;
pub mod origin;
pub mod replay;

use alloy_consensus::Receipt;
#[cfg(test)]
use alloy_consensus::{TxEnvelope, transaction::SignerRecoverable};
#[cfg(test)]
use alloy_eips::eip2718::Decodable2718;
use alloy_eips::eip2718::Typed2718;
use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use alloy_rlp::{Encodable, decode_exact, encode};
use alloy_trie::{EMPTY_ROOT_HASH, KECCAK_EMPTY, TrieAccount};
use anyhow::{Context as _, Result, ensure};
use eth_trie::{DB, EthTrie, MemoryDB, Trie};
use evm2::{
    AccountInfo, BaseEvmTypes, Evm, ExecutionConfig, PendingState, Precompiles, SpecId, Version,
    bytecode::Bytecode,
    env::BlockEnvExt as BlockEnv,
    ethereum::ethereum_tx_registry,
    evm::{Bal, BlockAccessIndex, Database, Db},
};
use metis_protocol::{ProtocolRules, ProtocolVersion, Schedule};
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
    pub protocol_version: ProtocolVersion,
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

impl BlockEnvironment {
    fn evm_block(&self) -> BlockEnv {
        BlockEnv {
            number: U256::from(self.number),
            beneficiary: self.coinbase,
            timestamp: U256::from(self.timestamp),
            gas_limit: U256::from(self.gas_limit),
            basefee: U256::from(self.base_fee),
            prevrandao: U256::ZERO,
            slot_num: U256::from(self.slot),
            ..Default::default()
        }
    }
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
    access: Bal,
    access_index: BlockAccessIndex,
}
impl State {
    fn open_trie(nodes: Arc<MemoryDB>, root: B256) -> Result<EthTrie<MemoryDB>> {
        // For a root already authenticated by the parent header or the
        // account proof, an absent root node is an incomplete Witness.
        use eth_trie::TrieError;
        EthTrie::from(nodes, root)
            .map_err(|err| match err {
                TrieError::InvalidStateRoot => TrieError::MissingTrieNode {
                    node_hash: root,
                    traversed: None,
                    root_hash: Some(root),
                    err_key: None,
                },
                other => other,
            })
            .with_context(|| format!("opening witnessed trie {root}"))
    }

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
            access_index: Default::default(),
            accounts: Self::open_trie(nodes.clone(), root)?,
            nodes,
            codes: codes
                .into_iter()
                .map(|code| (keccak256(&code), code))
                .collect(),
        })
    }

    fn next_access_index(&mut self) {
        self.access_index.increment();
    }

    fn storage_trie(&self, root: B256) -> Result<EthTrie<MemoryDB>> {
        if root == EMPTY_ROOT_HASH {
            return Ok(EthTrie::new(self.nodes.clone()));
        }
        Self::open_trie(self.nodes.clone(), root)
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
        let mut accounts = Self::open_trie(self.nodes.clone(), self.root)?;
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
        let before = acc.balance;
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
            .account_info
            .balance_update(self.access_index, &before, acc.balance);
        self.put(addr, acc);
        Ok(())
    }
    fn commit(&mut self, updates: PendingState) -> Result<()> {
        for changed in updates.account_changes().filter(|a| a.is_changed()) {
            let addr = changed.address;
            // Amsterdam finalization retains funded SELFDESTRUCT accounts.
            // Only an absent post-state removes the account.
            let Some(info) = changed.current else {
                self.updates.insert(addr, None);
                continue;
            };
            let mut acc = self.account(addr)?.unwrap_or_default();
            acc.balance = info.balance;
            acc.nonce = info.nonce;
            if changed.storage.wiped || changed.created {
                acc.storage_root = EMPTY_ROOT_HASH;
                self.updates.remove(&addr);
            }
            if info.code_hash != acc.code_hash {
                if info.code_hash != KECCAK_EMPTY {
                    let code = info
                        .code
                        .as_ref()
                        .context("missing changed code")?
                        .original_bytes();
                    ensure!(
                        keccak256(&code) == info.code_hash,
                        "changed code hash mismatch"
                    );
                    self.codes.insert(info.code_hash, code);
                }
                acc.code_hash = info.code_hash;
            }
            let update = self.put(addr, acc);
            for (&key, slot) in changed.storage.changed_slots() {
                let original = if changed.storage.wiped {
                    U256::ZERO
                } else {
                    slot.original
                };
                update.set_storage(key, original, slot.current);
            }
        }
        // Include reads as well as writes, alongside native changes at this index.
        self.access.commit(self.access_index, updates);
        Ok(())
    }
    fn storage(&mut self, addr: Address, slot: U256) -> Result<U256> {
        if let Some(update) = self.updates.get(&addr) {
            let Some(update) = update else {
                return Ok(U256::ZERO);
            };
            if let Some(value) = update.slots.get(&slot) {
                return Ok(value.current);
            }
        }
        let root = self.account(addr)?.unwrap_or_default().storage_root;
        self.storage_value(slot, root)
    }
}
impl Database for State {
    type Error = std::io::Error;
    fn get_account(&mut self, &addr: &Address) -> Result<Option<AccountInfo>, Self::Error> {
        Ok(self
            .account(addr)
            .map_err(std::io::Error::other)?
            .map(|acc| AccountInfo::new(acc.balance, acc.nonce, acc.code_hash, None)))
    }
    fn get_storage(&mut self, addr: &Address, slot: &U256) -> Result<U256, Self::Error> {
        self.storage(*addr, *slot).map_err(std::io::Error::other)
    }
    fn get_code_by_hash(&mut self, &hash: &B256) -> Result<Bytecode, Self::Error> {
        if hash == KECCAK_EMPTY {
            return Ok(Bytecode::default());
        }
        let code = self
            .codes
            .get(&hash)
            .context("missing contract code")
            .map_err(std::io::Error::other)?;
        Bytecode::new_raw_checked(code.clone()).map_err(std::io::Error::other)
    }
    fn get_block_hash(&mut self, number: &U256) -> Result<B256, Self::Error> {
        let number = u64::try_from(*number).map_err(std::io::Error::other)?;
        if number < self.genesis_number {
            return Ok(B256::ZERO);
        }
        self.ancestors
            .get(&number)
            .copied()
            .context("missing BLOCKHASH ancestor")
            .map_err(std::io::Error::other)
    }
}

fn evm(db: &mut State, spec: SpecId, chain_id: u64, block: BlockEnv) -> Evm<'_, BaseEvmTypes> {
    let mut version = Version::new(spec);
    version.chain_id = chain_id;
    Evm::new_with_execution_config(
        ExecutionConfig::for_spec_and_version(spec, version),
        spec,
        block,
        ethereum_tx_registry(spec),
        Db::new(db),
        Precompiles::base(spec),
    )
}

fn spec_id(rules: &ProtocolRules) -> Result<SpecId> {
    ensure!(
        rules.execution_config.is_amsterdam_at_genesis(),
        "unsupported EVM configuration"
    );
    Ok(SpecId::AMSTERDAM)
}

/// The caller authenticates the post-BeginNormal root and the block's parent
/// independently of the interval provider.
pub struct IntervalAnchor {
    pub genesis_number: u64,
    pub pre_root: B256,
    pub parent_hash: B256,
    pub protocol_version: ProtocolVersion,
    pub network_instance_id: B256,
    pub execution_time: u64,
}

/// Replay the supplied environment and transactions from the authenticated anchor.
/// A historical claim must also bind the public block environment and ordered
/// transaction hashes to the independently authenticated execution record.
pub fn execute(anchor: IntervalAnchor, environment: Environment, input: Witness) -> Result<Public> {
    let schedule = metis_protocol::ReplaySchedule::client(anchor.network_instance_id);
    execute_with_schedule(schedule, anchor, environment, input)
}

/// A transaction subproof uses the same approved prefix as its parent State task.
pub fn execute_with_schedule(
    schedule: metis_protocol::ReplaySchedule<'_>,
    anchor: IntervalAnchor,
    environment: Environment,
    input: Witness,
) -> Result<Public> {
    ensure!(
        schedule.network() == anchor.network_instance_id,
        "unexpected transaction schedule network"
    );
    let rules = schedule.open_rules(anchor.execution_time)?;
    execute_interval(anchor, environment, input, rules)
}

fn execute_interval(
    anchor: IntervalAnchor,
    environment: Environment,
    input: Witness,
    rules: &ProtocolRules,
) -> Result<Public> {
    ensure!(
        environment.pre_root == anchor.pre_root
            && environment.block.protocol_version == anchor.protocol_version
            && environment.block.timestamp == anchor.execution_time
            && rules.protocol_version == anchor.protocol_version,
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
    let (parent, ancestors) =
        normal::authenticate_headers(headers, anchor.parent_hash, parent_number)?;
    ensure!(
        parent.timestamp < anchor.execution_time,
        "interval execution time precedes parent"
    );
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
    execute_prefix(environment, &input.transactions, &mut db, rules)
}

fn execute_prefix(
    p: Environment,
    transactions: &[Bytes],
    db: &mut State,
    rules: &ProtocolRules,
) -> Result<Public> {
    ensure!(
        p.block.operations_vault == metis_protocol::addresses::L2_OPERATIONS_VAULT
            && p.block.treasury == metis_protocol::addresses::L2_TREASURY,
        "invalid system addresses"
    );
    ensure!(p.block.excess_blob_gas == 0, "unsupported blob environment");
    ensure!(!transactions.is_empty(), "empty transaction prefix");
    let spec_id = spec_id(rules)?;
    let mut meter = TransactionMeter::default();
    let mut post_root = p.pre_root;
    let mut results = Vec::with_capacity(transactions.len());
    for transaction in transactions {
        let (_, _, receipt) = execute_transaction(
            &p.block,
            spec_id,
            rules.da_envelope_units,
            &mut meter,
            transaction,
            db,
        )?;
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
    fn check_reservation(&self, block_limit: u64, gas_limit: u32) -> Result<()> {
        // Only the execution reservation is capped. State reserves the full limit.
        let gas_limit = u64::from(gas_limit);
        let execution = gas_limit.min(alloy_eips::eip7825::MAX_TX_GAS_LIMIT_OSAKA);
        ensure!(
            execution <= block_limit - self.execution_gas
                && gas_limit <= block_limit - self.state_gas,
            admission::Fault("block gas limit reached")
        );
        Ok(())
    }
}

fn execute_transaction(
    p: &BlockEnvironment,
    spec_id: SpecId,
    envelope_units: u32,
    meter: &mut TransactionMeter,
    transaction: &Bytes,
    db: &mut State,
) -> Result<(Bytes, alloy_primitives::Bloom, TransactionReceipt)> {
    let (envelope, sender, balance_before_gas) =
        admission::admit(p, envelope_units, meter, transaction, db)?;
    let tx_type = envelope.ty();
    let tx_hash = keccak256(transaction);
    let signed: alloy_consensus::EthereumTxEnvelope<alloy_consensus::TxEip4844> = envelope.into();
    let user = alloy_consensus::transaction::Recovered::new_unchecked(
        evm2::ethereum::TxEnvelope::from(signed),
        sender,
    );
    // Admission mirrors geth's gas purchase before the intrinsic check.
    // The engine charges gas in its own journal. Start that journal from
    // the same post-DA balance and commit the resulting balance once.
    let result = {
        let mut machine = evm(db, spec_id, p.chain_id, p.evm_block());
        machine
            .state_mut()
            .account(&sender)?
            .override_balance(balance_before_gas);
        machine
            .transact(&user)
            .map_err(admission::classify)?
            .detach()
    };
    let success = result.result.is_success();
    let gas_used = result.result.tx_gas_used();
    meter.execution_gas = meter
        .execution_gas
        .checked_add(result.result.execution_gas_spent())
        .context("execution gas overflow")?;
    meter.state_gas = meter
        .state_gas
        .checked_add(result.result.state_gas_spent())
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
        logs: result.result.logs,
    }
    .with_bloom();
    let mut encoded = Vec::new();
    if tx_type != 0 {
        encoded.push(tx_type);
    }
    receipt.encode(&mut encoded);
    let receipt_hash = keccak256(&encoded);
    db.commit(result.pending_state)?;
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
                protocol_version: environment.block.protocol_version,
                network_instance_id: serde_json::from_value(
                    serde_json::from_str::<serde_json::Value>(include_str!(
                        "../../../spec/genesis/manifest.json"
                    ))?["Instance"]
                        .clone(),
                )?,
                execution_time: environment.block.timestamp,
            },
            environment,
            witness,
        )
    }

    #[test]
    fn partial_witness_replaces_leaves_before_pruning() -> Result<()> {
        let db = Arc::new(MemoryDB::new(false));
        let mut storage = EthTrie::new(db.clone());
        let survivor = Address::repeat_byte(3);
        let info = AccountInfo::default().with_nonce(1);
        let mut change = PendingState::default();
        change.insert_account(survivor, Some(info.clone()), Some(info.clone()));
        // The cumulative overlay uses BTreeMap. Make a single sorted pass
        // delete first for both storage and accounts, regardless of EVM map order.
        let old = keccak256(U256::ZERO.to_be_bytes::<32>());
        let new = keccak256(U256::from(1).to_be_bytes::<32>());
        let sibling = keccak256(U256::from(2).to_be_bytes::<32>());
        change.insert_storage(survivor, U256::ZERO, U256::from(1), U256::ZERO);
        change.insert_storage(survivor, U256::from(1), U256::ZERO, U256::from(1));
        for key in [old, sibling] {
            storage.insert(key.as_slice(), &encode(U256::from(1)))?;
        }
        let mut updates = PendingState::default();
        let removed = Address::repeat_byte(1);
        let created = Address::repeat_byte(2);
        updates.insert_account(removed, Some(info.clone()), None);
        updates.insert_account(created, None, Some(info));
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
        partial.commit(change)?;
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
        // EL #1 at Genesis has base fee 875000000 and blob base fee 1.
        assert_eq!(p.block.da_price, 875_001);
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
            let got = execute_prefix(
                p.clone(),
                &input.witness.transactions[..=i],
                &mut db,
                p.block.protocol_version.rules()?,
            )?;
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
        let got = execute_prefix(
            p.clone(),
            &input.witness.transactions,
            &mut db,
            p.block.protocol_version.rules()?,
        )?;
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
            db.get_code_by_hash(&acc.code_hash)?
                .original_bytes()
                .as_ref(),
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
        let token = metis_protocol::addresses::L2_ETH;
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
        let got = execute_prefix(
            p.clone(),
            &input.witness.transactions,
            &mut db,
            p.block.protocol_version.rules()?,
        )?;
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
        meter.check_reservation(block_limit, u32::MAX)?;
        meter.execution_gas += 1;
        let err = meter.check_reservation(block_limit, u32::MAX).unwrap_err();
        assert_eq!(
            err.downcast::<admission::Fault>()?.0,
            "block gas limit reached"
        );
        meter.execution_gas = 0;
        meter.state_gas = block_limit - 4_294_967_295;
        meter.check_reservation(block_limit, u32::MAX)?;
        meter.state_gas += 1;
        let err = meter.check_reservation(block_limit, u32::MAX).unwrap_err();
        assert_eq!(
            err.downcast::<admission::Fault>()?.0,
            "block gas limit reached"
        );
        Ok(())
    }

    #[test]
    fn transaction_ordering() -> Result<()> {
        let rows: serde_json::Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/invalid-transaction.json"
        ))?;
        let sender: Address = serde_json::from_value(rows["sender"].clone())?;
        let fixture = wallet();
        let mut block = fixture.public.environment.block;
        block.base_fee = 1;
        block.chain_id = 761001;
        block.da_price = 1;
        let caps = rows["floorCap"].as_array().unwrap();
        assert_eq!(caps.len(), 2);
        let version = Version::base(SpecId::AMSTERDAM);
        for row in caps {
            let data = vec![0; usize::try_from(row["zeroBytes"].as_u64().unwrap())?].into();
            let (intrinsic, floor) = evm2::ethereum::intrinsic_and_floor_gas(
                version,
                sender,
                Address::with_last_byte(1).into(),
                &data,
                0,
                0,
                U256::ZERO,
            );
            let gas = row["gas"].as_u64().unwrap();
            assert_eq!(floor, row["floor"].as_u64().unwrap());
            assert!(floor <= gas && intrinsic <= gas);
            let result =
                evm2::ethereum::validate_execution_gas_limit_cap(version, gas, intrinsic, floor)
                    .map_err(admission::classify);
            if row["first"] == "valid" {
                result.with_context(|| row["name"].to_string())?;
            } else {
                assert_eq!(
                    result.unwrap_err().downcast::<admission::Fault>()?.0,
                    row["first"]
                );
            }
        }
        let rows = rows["ordering"].as_array().unwrap();
        assert_eq!(rows.len(), 43);
        // Authenticate the parent root but withhold just the sender leaf.
        let mut accounts = EthTrie::new(Arc::new(MemoryDB::new(false)));
        let path = keccak256(sender);
        for addr in [sender, block.operations_vault] {
            accounts.insert(keccak256(addr).as_slice(), &encode(TrieAccount::default()))?;
        }
        let root = accounts.root_hash()?;
        let mut proof = accounts.get_proof(path.as_slice())?;
        assert!(proof.len() >= 2);
        proof.pop();
        let mut missing = State::open(root, proof.into_iter().map(Bytes::from).collect(), vec![])?;
        assert!(missing.account(sender).is_err());
        for row in rows {
            let raw: Bytes = if let Some(len) = row["zeroInitcode"].as_u64() {
                let prefix: Bytes = serde_json::from_value(row["prefix"].clone())?;
                let suffix: Bytes = serde_json::from_value(row["suffix"].clone())?;
                let mut init = prefix.to_vec();
                init.resize(init.len() + usize::try_from(len)?, 0);
                init.extend_from_slice(&suffix);
                init.into()
            } else {
                serde_json::from_value(row["raw"].clone())?
            };
            let balance = U256::from(row["balance"].as_u64().unwrap());
            let debit = U256::from(row["debit"].as_u64().unwrap());
            let meter = TransactionMeter::default();
            let absent = admission::admit(&block, 128, &meter, &raw, &mut missing).unwrap_err();
            if debit != U256::ZERO || row["first"] == "DA balance" {
                assert!(
                    !absent.is::<admission::Fault>(),
                    "missing account: {absent:#}"
                );
            } else {
                assert_eq!(absent.downcast::<admission::Fault>()?.0, row["first"]);
            }
            let mut db = State::open(
                fixture.public.environment.pre_root,
                fixture.witness.nodes.clone(),
                vec![],
            )?;
            db.put(
                sender,
                TrieAccount {
                    balance,
                    nonce: row["stateNonce"].as_str().unwrap_or("0").parse()?,
                    ..Default::default()
                },
            );
            db.put(block.operations_vault, TrieAccount::default());
            db.put(block.coinbase, TrieAccount::default());
            db.put(block.treasury, TrieAccount::default());
            db.put(Address::with_last_byte(1), TrieAccount::default());
            // The wallet Witness covers a call. The creation cases also
            // need an absent destination in this synthetic starting state.
            if row["zeroInitcode"].is_number() {
                db.updates.insert(sender.create(0), None);
            }
            let result = execute_transaction(
                &block,
                SpecId::AMSTERDAM,
                128,
                &mut TransactionMeter::default(),
                &raw,
                &mut db,
            );
            if row["first"] == "valid" {
                result?;
            } else {
                assert_eq!(
                    result.unwrap_err().downcast::<admission::Fault>()?.0,
                    row["first"]
                );
            }
            if row["first"] != "valid" {
                let gas_debit = U256::from(row["gasDebit"].as_u64().unwrap_or_default());
                assert_eq!(
                    db.account(sender)?.unwrap().balance,
                    balance - debit - gas_debit
                );
            }
            assert_eq!(db.account(block.operations_vault)?.unwrap().balance, debit);
            if row["first"] == "fee below base" {
                let code = Bytes::from_static(&[0]);
                let code_hash = keccak256(&code);
                db.codes.insert(code_hash, code);
                db.put(
                    sender,
                    TrieAccount {
                        balance,
                        code_hash,
                        ..Default::default()
                    },
                );
                let err = admission::admit(&block, 128, &meter, &raw, &mut db).unwrap_err();
                assert_eq!(err.downcast::<admission::Fault>()?.0, "sender code");
            }
            // A gas overflow precedes the delegation read. Fee checks require it.
            let gas_overflow = row["first"] == "transaction total gas limit exceeded";
            if gas_overflow || row["first"] == "fee below base" {
                db.put(
                    sender,
                    TrieAccount {
                        balance,
                        code_hash: keccak256([&[0xef, 1, 0][..], &[1; 20]].concat()),
                        ..Default::default()
                    },
                );
                let err = admission::admit(&block, 128, &meter, &raw, &mut db).unwrap_err();
                if gas_overflow {
                    assert_eq!(err.downcast::<admission::Fault>()?.0, row["first"]);
                } else {
                    assert!(
                        !err.is::<admission::Fault>(),
                        "missing sender code: {err:#}"
                    );
                }
            }
        }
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
            input.witness.nodes.clone(),
            input.witness.codes.clone(),
        )?;
        let rules = environment.block.protocol_version.rules()?;
        let prefix = execute_prefix(environment, &input.witness.transactions, &mut db, rules)?;
        let mut meter = TransactionMeter {
            execution_gas: prefix.execution_gas,
            state_gas: prefix.state_gas,
            cumulative_gas_used: prefix.results[0].receipt.cumulative_gas_used,
        };
        let err = execute_transaction(
            &prefix.environment.block,
            SpecId::AMSTERDAM,
            rules.da_envelope_units,
            &mut meter,
            &input.witness.transactions[0],
            &mut db,
        )
        .unwrap_err();
        // Reusing this approval first violates the evolved nonce. Keep the
        // cumulative meter and restore the sender to isolate gas reservation.
        assert_eq!(err.downcast::<admission::Fault>()?.0, "nonce");
        let mut fresh = State::open(
            prefix.environment.pre_root,
            input.witness.nodes,
            input.witness.codes,
        )?;
        let err = execute_transaction(
            &prefix.environment.block,
            SpecId::AMSTERDAM,
            rules.da_envelope_units,
            &mut meter,
            &input.witness.transactions[0],
            &mut fresh,
        )
        .unwrap_err();
        assert_eq!(
            err.downcast::<admission::Fault>()?.0,
            "block gas limit reached"
        );
        Ok(())
    }

    #[test]
    fn execution_requires_authenticated_paths_and_code() {
        let input = wallet();
        let token = metis_protocol::addresses::L2_ETH;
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
