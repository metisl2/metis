//! Gloas source verification for V1. JSON inputs use
//! Beacon API light-client objects and execution RPC header fields.
use crate::keccak256;
use alloy_consensus::Header;
use alloy_primitives::{B256, Bytes, U256, U512, hex};
use anyhow::{Context, Result, ensure};
use blst::{
    BLST_ERROR,
    min_pk::{PublicKey, Signature},
};
use serde_json::Value;
use sha2::{Digest, Sha256};
use std::{cmp::Ordering, fmt, num::NonZeroU64};

mod authority;
mod authority_abi;
pub mod history;

pub use authority::{Authority, blob_forks, decode_authority};
pub use authority_abi::{
    AuthorityWords, BlobForkWords, L1_AUTHORITY_TAG, authority_hash, authority_words,
};

const HOODI_GENESIS: alloy_primitives::B256 =
    alloy_primitives::b256!("bbe312868b376a3001692a646dd2d7d1e4406380dfd86b98aa8a34d1557c971b");
const HOODI_GLOAS_SLOT: u64 = 143_616 * MAINNET.slots_per_epoch;

#[derive(Debug, PartialEq, Eq)]
struct Preset {
    historical_slots: u64,
    slots_per_epoch: u64,
    epochs_per_period: u64,
    committee_size: usize,
}
const MAINNET: Preset = Preset {
    historical_slots: 8192,
    slots_per_epoch: 32,
    epochs_per_period: 256,
    committee_size: 512,
};
const MINIMAL: Preset = Preset {
    historical_slots: 64,
    slots_per_epoch: 8,
    epochs_per_period: 8,
    committee_size: 32,
};
const CURRENT_COMMITTEE_GINDEX: usize = 2945;
const GLOAS: &str = "gloas";
const GLOAS_FINALIZED_ROOT: usize = 735;
const GLOAS_NEXT_COMMITTEE: usize = 2946;
const GLOAS_PARENT_HASH: usize = 2856;

type Root = [u8; 32];
fn text(v: &Value) -> Result<&str> {
    v.as_str().context("missing string")
}
fn bytes(v: &Value) -> Result<Vec<u8>> {
    let encoded = text(v)?;
    ensure!(encoded.starts_with("0x"), "hex prefix");
    Ok(hex::decode(encoded)?)
}
fn fixed<const N: usize>(v: &Value) -> Result<[u8; N]> {
    bytes(v)?
        .try_into()
        .map_err(|_| anyhow::anyhow!("wrong field length"))
}
fn list(v: &Value) -> Result<&[Value]> {
    if v.is_null() {
        return Ok(&[]);
    }
    Ok(v.as_array().context("expected proof list")?.as_slice())
}
fn num(v: &Value) -> Result<u64> {
    Ok(text(v)?.parse()?)
}
fn word(n: u64) -> Root {
    let mut a = [0; 32];
    a[..8].copy_from_slice(&n.to_le_bytes());
    a
}
fn pair(a: Root, b: Root) -> Root {
    Sha256::digest([a, b].concat()).into()
}
fn chunks(bytes: &[u8]) -> Root {
    tree_hash::merkle_root(bytes, 1).0
}
fn container(roots: &[Root]) -> Root {
    chunks(&roots.concat())
}
fn state_branch(leaf: Root, proof: &Value, index: usize, root: Root) -> Result<()> {
    let items = list(proof)?;
    let depth = index.ilog2() as usize;
    let (padding, siblings) = items.split_at(
        items
            .len()
            .checked_sub(depth)
            .context("short state branch")?,
    );
    for node in padding {
        ensure!(
            fixed::<32>(node)? == [0; 32],
            "invalid state branch padding"
        );
    }
    branch(leaf, siblings, index as u64, root)
}

fn branch(mut leaf: Root, proof: &[Value], mut index: u64, root: Root) -> Result<()> {
    for sibling in proof {
        ensure!(index > 1, "long branch");
        let other = fixed(sibling)?;
        leaf = if index.is_multiple_of(2) {
            pair(leaf, other)
        } else {
            pair(other, leaf)
        };
        index /= 2;
    }
    ensure!(index == 1 && leaf == root, "incorrect branch");
    Ok(())
}
fn beacon(h: &Value) -> Result<Root> {
    Ok(container(&[
        word(num(&h["slot"])?),
        word(num(&h["proposer_index"])?),
        fixed(&h["parent_root"])?,
        fixed(&h["state_root"])?,
        fixed(&h["body_root"])?,
    ]))
}
fn committee(c: &Value, size: usize) -> Result<Root> {
    let keys = c["pubkeys"].as_array().context("missing committee")?;
    ensure!(keys.len() == size, "committee size");
    let roots = keys
        .iter()
        .map(|k| Ok(chunks(&fixed::<48>(k)?)))
        .collect::<Result<Vec<_>>>()?;
    Ok(pair(
        container(&roots),
        chunks(&fixed::<48>(&c["aggregate_pubkey"])?),
    ))
}
fn attest(update: &Value, keys: &Value, domain: Root, size: usize) -> Result<()> {
    let a = &update["sync_aggregate"];
    let bits = bytes(&a["sync_committee_bits"])?;
    ensure!(bits.len() == size / 8, "committee bitvector length");
    let mut signers = Vec::new();
    for (i, key) in keys["pubkeys"]
        .as_array()
        .context("missing committee")?
        .iter()
        .enumerate()
    {
        if bits[i / 8] & (1 << (i % 8)) != 0 {
            signers.push(
                PublicKey::key_validate(&fixed::<48>(key)?)
                    .map_err(|_| anyhow::anyhow!("invalid BLS key"))?,
            );
        }
    }
    ensure!(signers.len() * 3 >= 2 * size, "insufficient participation");
    let sig = Signature::sig_validate(&fixed::<96>(&a["sync_committee_signature"])?, true)
        .map_err(|_| anyhow::anyhow!("invalid BLS signature"))?;
    let msg = pair(beacon(&update["attested_header"]["beacon"])?, domain);
    let result = sig.fast_aggregate_verify(
        true,
        &msg,
        b"BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_",
        &signers.iter().collect::<Vec<_>>(),
    );
    ensure!(
        result == BLST_ERROR::BLST_SUCCESS,
        "wrong committee signature"
    );
    Ok(())
}
fn executed_hash(header: &Value) -> Result<Root> {
    ensure!(
        header.get("execution").is_none(),
        "unexpected execution payload"
    );
    let hash = fixed(&header["execution_block_hash"])?;
    branch(
        hash,
        list(&header["execution_branch"])?,
        GLOAS_PARENT_HASH as u64,
        fixed(&header["beacon"]["body_root"])?,
    )?;
    Ok(hash)
}
fn quantity(v: &Value) -> Result<U256> {
    let digits = text(v)?.strip_prefix("0x").context("quantity prefix")?;
    ensure!(
        !digits.is_empty()
            && (digits.len() == 1 || !digits.starts_with('0'))
            && digits.bytes().all(|b| b.is_ascii_hexdigit()),
        "bad quantity"
    );
    Ok(U256::from_str_radix(digits, 16)?)
}

struct ExecutionHeader {
    hash: Root,
    parent: Root,
    state: Root,
    number: u64,
    time: u64,
    slot: u64,
    base_fee: U256,
    excess_blob_gas: u64,
}

fn execution(h: &Value) -> Result<ExecutionHeader> {
    decode_execution(h, false)
}

// Only the pinned Hoodi block zero uses the older identity header layout.
// Every authenticated payload and intermediate header still requires Amsterdam.
fn decode_execution(h: &Value, hoodi_genesis: bool) -> Result<ExecutionHeader> {
    let base_fee = quantity(&h["baseFeePerGas"])?;
    let excess_blob_gas = quantity(&h["excessBlobGas"])?.try_into()?;
    let (requests_hash, block_access_list_hash, slot_number) = if hoodi_genesis {
        ensure!(
            h["slotNumber"].is_null()
                && h["requestsHash"].is_null()
                && h["blockAccessListHash"].is_null(),
            "unexpected Hoodi genesis fields"
        );
        (None, None, None)
    } else {
        (
            Some(fixed::<32>(&h["requestsHash"])?.into()),
            Some(fixed::<32>(&h["blockAccessListHash"])?.into()),
            Some(quantity(&h["slotNumber"])?.try_into()?),
        )
    };
    let narrow_fee = u64::try_from(base_fee).ok();
    let header = Header {
        parent_hash: fixed::<32>(&h["parentHash"])?.into(),
        ommers_hash: fixed::<32>(&h["sha3Uncles"])?.into(),
        beneficiary: fixed::<20>(&h["miner"])?.into(),
        state_root: fixed::<32>(&h["stateRoot"])?.into(),
        transactions_root: fixed::<32>(&h["transactionsRoot"])?.into(),
        receipts_root: fixed::<32>(&h["receiptsRoot"])?.into(),
        logs_bloom: fixed::<256>(&h["logsBloom"])?.into(),
        difficulty: quantity(&h["difficulty"])?,
        number: quantity(&h["number"])?.try_into()?,
        gas_limit: quantity(&h["gasLimit"])?.try_into()?,
        gas_used: quantity(&h["gasUsed"])?.try_into()?,
        timestamp: quantity(&h["timestamp"])?.try_into()?,
        extra_data: bytes(&h["extraData"])?.into(),
        mix_hash: fixed::<32>(&h["mixHash"])?.into(),
        nonce: fixed::<8>(&h["nonce"])?.into(),
        base_fee_per_gas: Some(narrow_fee.unwrap_or_default()),
        withdrawals_root: Some(fixed::<32>(&h["withdrawalsRoot"])?.into()),
        blob_gas_used: Some(quantity(&h["blobGasUsed"])?.try_into()?),
        excess_blob_gas: Some(excess_blob_gas),
        parent_beacon_block_root: Some(fixed::<32>(&h["parentBeaconBlockRoot"])?.into()),
        requests_hash,
        block_access_list_hash,
        slot_number,
    };
    let hash = if narrow_fee.is_some() {
        header.hash_slow().0
    } else {
        // Alloy only stores u64 fees. Replace the London placeholder with
        // the full uint256 while retaining Alloy's fork-dependent field order.
        const BASE_FEE_INDEX: usize = 15;
        let mut fields: Vec<Bytes> = alloy_rlp::decode_exact(alloy_rlp::encode(&header))?;
        fields[BASE_FEE_INDEX] = base_fee.to_be_bytes_trimmed_vec().into();
        keccak256(&alloy_rlp::encode(fields)).0
    };
    Ok(ExecutionHeader {
        hash,
        parent: header.parent_hash.0,
        state: header.state_root.0,
        number: header.number,
        time: header.timestamp,
        slot: slot_number.unwrap_or_default(),
        base_fee,
        excess_blob_gas,
    })
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Anchor {
    pub finalized: Root,
    pub fork_version: [u8; 4],
    pub slot: u64,
    pub execution: Root,
    pub number: u64,
    pub state: Root,
    pub time: u64,
    pub base_fee: U256,
    pub blob_fee: U256,
}
// The empty Gloas header commits a zero leaf in a genesis committee
// transition. A populated header always commits its Beacon header root.
fn transition_leaf(header: &Value, period: u64) -> Result<Root> {
    let h = &header["beacon"];
    if period == 0
        && num(&h["slot"])? == 0
        && num(&h["proposer_index"])? == 0
        && ["parent_root", "state_root", "body_root"]
            .iter()
            .all(|key| fixed::<32>(&h[key]).ok() == Some([0; 32]))
    {
        let proof = list(&header["execution_branch"])?;
        ensure!(
            header.get("execution").is_none()
                && fixed::<32>(&header["execution_block_hash"])? == [0; 32]
                && proof.len() == GLOAS_PARENT_HASH.ilog2() as usize
                && proof.iter().all(|v| fixed::<32>(v).ok() == Some([0; 32])),
            "invalid empty Gloas checkpoint"
        );
        return Ok([0; 32]);
    }
    beacon(h)
}

// A transition authenticates the next committee from finality in the current period.
fn verify_committee_slots(
    period_slots: u64,
    period: u64,
    finalized: u64,
    attested: u64,
    signed: u64,
    target: u64,
) -> Result<()> {
    ensure!(
        finalized / period_slots == period
            && signed / period_slots == period
            && finalized <= attested
            && attested < signed
            && signed <= target,
        "committee period"
    );
    Ok(())
}
/// Verify the complete finalized Gloas association at the selected trusted checkpoint.
pub fn authenticate(auth: &Value, e: &Value) -> Result<Anchor> {
    Authority::parse(auth)?.authenticate(e)
}

fn verify_anchor(auth: &Authority, e: &Value) -> Result<Anchor> {
    let hoodi = auth.genesis == HOODI_GENESIS;
    let preset = auth.preset;
    let period_slots = preset.slots_per_epoch * preset.epochs_per_period;
    let mut domain = [0; 32];
    domain[0] = 7;
    domain[4..].copy_from_slice(&pair(chunks(&auth.fork), auth.validators)[..28]);
    let genesis_header = decode_execution(&e["executionGenesis"], hoodi)?;
    ensure!(
        genesis_header.hash == auth.genesis.0
            && genesis_header.number == 0
            && genesis_header.slot == 0
            && (hoodi || genesis_header.time == auth.genesis_time),
        "execution genesis"
    );
    let boot = &e["bootstrap"]["data"];
    let start = &boot["header"]["beacon"];
    let checkpoint = beacon(start)?;
    ensure!(
        e["bootstrap"]["version"] == GLOAS
            && num(&start["slot"])? >= auth.first_slot
            && checkpoint == auth.checkpoint,
        "checkpoint"
    );
    let mut keys = &boot["current_sync_committee"];
    state_branch(
        committee(keys, preset.committee_size)?,
        &boot["current_sync_committee_branch"],
        CURRENT_COMMITTEE_GINDEX,
        fixed(&start["state_root"])?,
    )?;
    let d = &e["light"]["data"];
    let target = num(&d["signature_slot"])?;
    let mut period = num(&start["slot"])? / period_slots;
    for wrapper in list(&e["updates"])? {
        if period >= target / period_slots {
            break;
        }
        let u = &wrapper["data"];
        let h = &u["attested_header"]["beacon"];
        let f = &u["finalized_header"]["beacon"];
        ensure!(wrapper["version"] == GLOAS, "committee fork");
        verify_committee_slots(
            period_slots,
            period,
            num(&f["slot"])?,
            num(&h["slot"])?,
            num(&u["signature_slot"])?,
            target,
        )?;
        attest(u, keys, domain, preset.committee_size)?;
        let root = fixed(&h["state_root"])?;
        state_branch(
            transition_leaf(&u["finalized_header"], period)?,
            &u["finality_branch"],
            GLOAS_FINALIZED_ROOT,
            root,
        )?;
        keys = &u["next_sync_committee"];
        state_branch(
            committee(keys, preset.committee_size)?,
            &u["next_sync_committee_branch"],
            GLOAS_NEXT_COMMITTEE,
            root,
        )?;
        period += 1;
    }
    let f = &d["finalized_header"];
    let h = &d["attested_header"];
    let slot = num(&f["beacon"]["slot"])?;
    let observed = num(&h["beacon"]["slot"])?;
    let finalized = beacon(&f["beacon"])?;
    ensure!(
        e["light"]["version"] == GLOAS
            && period == target / period_slots
            && target > observed
            && observed >= slot
            && (slot > num(&start["slot"])?
                || (slot == num(&start["slot"])? && finalized == checkpoint)),
        "finalized slots"
    );
    attest(d, keys, domain, preset.committee_size)?;
    state_branch(
        finalized,
        &d["finality_branch"],
        GLOAS_FINALIZED_ROOT,
        fixed(&h["beacon"]["state_root"])?,
    )?;
    executed_hash(h)?;
    anchor_at(auth, e, f)
}

/// The Anchor a finalized header names, from its execution header. The caller
/// has shown the header is finalized; this checks only its execution.
fn anchor_at(auth: &Authority, e: &Value, f: &Value) -> Result<Anchor> {
    let slot = num(&f["beacon"]["slot"])?;
    let finalized = beacon(&f["beacon"])?;
    let executed = executed_hash(f)?;
    let el = execution(&e["header"])?;
    ensure!(el.hash == executed, "execution block hash");
    let time = el.time;
    ensure!(
        auth.execution_slot(time, slot)? == el.slot,
        "execution timestamp"
    );
    let blob_fee = blob_base_fee(auth.schedule.fraction_at(time)?, el.excess_blob_gas)?;
    Ok(Anchor {
        finalized,
        fork_version: auth.fork,
        slot,
        execution: el.hash,
        number: el.number,
        state: el.state,
        time,
        base_fee: el.base_fee,
        blob_fee,
    })
}
fn blob_base_fee(den: NonZeroU64, excess: u64) -> Result<U256> {
    // The running sum is bounded by a uint256 fee times a uint64
    // denominator. Multiplying a term by excess needs up to 384 bits.
    let den = U512::from(den.get());
    let mut term = den;
    let mut sum = U512::ZERO;
    let mut i = U512::ONE;
    while !term.is_zero() {
        sum += term;
        ensure!(
            sum.bit_len() <= U256::BITS + u64::BITS as usize,
            "blob fee overflow"
        );
        term = (term * U512::from(excess)) / den / i;
        i += U512::ONE;
    }
    let fee = sum / den;
    ensure!(fee.bit_len() <= U256::BITS, "uint256 overflow");
    Ok(fee.to())
}

/// Two authenticated finalized facts cannot belong to the same history.
#[derive(Debug)]
pub struct FinalityConflict;

impl fmt::Display for FinalityConflict {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("conflicting authenticated finalized history")
    }
}
impl std::error::Error for FinalityConflict {}

/// Verify the descending hash paths from a newly authenticated endpoint.
pub fn successor(auth: &Value, parent: &Anchor, history: &Value) -> Result<Anchor> {
    Authority::parse(auth)?.successor(parent, history)
}

/// Authenticate a later Beacon observation. A repeated EL block leaves the
/// published Anchor intact after the Beacon ancestry has been checked.
pub fn advancing_anchor(auth: &Value, parent: &Anchor, history: &Value) -> Result<Option<Anchor>> {
    verify_observation(&Authority::parse(auth)?, parent, history)
}

fn verify_observation(
    auth: &Authority,
    parent: &Anchor,
    history: &Value,
) -> Result<Option<Anchor>> {
    let evidence = &history["Evidence"];
    let child = auth.authenticate(evidence)?;
    let beacon_order = child.slot.cmp(&parent.slot);
    let exec_order = child.number.cmp(&parent.number);
    if (exec_order != Ordering::Equal && exec_order != beacon_order)
        || (exec_order == Ordering::Equal && child.execution != parent.execution)
        || (beacon_order == Ordering::Equal && child.finalized != parent.finalized)
    {
        return Err(FinalityConflict.into());
    }
    match beacon_order {
        Ordering::Equal => return Ok(None),
        Ordering::Less => anyhow::bail!("older observation requires archived history"),
        Ordering::Greater => {}
    }
    let mut number = child.number;
    let mut hash = child.execution;
    if number > parent.number {
        number -= 1;
        hash = fixed(&evidence["header"]["parentHash"])?;
    }
    for h in list(&history["Execution"])? {
        let header = execution(h)?;
        ensure!(
            number > parent.number && header.hash == hash && header.number == number,
            "execution ancestry"
        );
        hash = header.parent;
        number -= 1;
    }
    ensure!(number == parent.number, "incomplete execution ancestry");
    if hash != parent.execution {
        return Err(FinalityConflict.into());
    }
    let mut slot = child.slot;
    hash = fixed(&evidence["light"]["data"]["finalized_header"]["beacon"]["parent_root"])?;
    for h in list(&history["Beacon"])? {
        let prev = num(&h["slot"])?;
        ensure!(beacon(h)? == hash && prev < slot, "Beacon ancestry");
        if prev <= parent.slot {
            if hash != parent.finalized {
                return Err(FinalityConflict.into());
            }
            anyhow::bail!("redundant Beacon parent in ancestry");
        }
        slot = prev;
        hash = fixed(&h["parent_root"])?;
    }
    if hash != parent.finalized {
        if slot - parent.slot == 1 {
            return Err(FinalityConflict.into());
        }
        anyhow::bail!("incomplete Beacon ancestry");
    }
    Ok((child.number > parent.number).then_some(child))
}

#[derive(ssz_derive::Decode, tree_hash_derive::TreeHash)]
struct Origin {
    number: u64,
    time: u64,
    execution: Root,
    state: Root,
    genesis: Root,
    authentication_version: Root,
}

/// The nested SSZ value committed by PublicationPlan. Decoding a preimage
/// establishes its content, while History authenticates the underlying facts.
#[derive(ssz_derive::Decode, tree_hash_derive::TreeHash)]
pub struct AnchorValue {
    origin: Origin,
    finalized: Root,
    slot: u64,
    base_fee: Root,
    blob_fee: Root,
    fork_version: [u8; 4],
}

impl Anchor {
    /// SSZ root of the native source record (namespace 9).
    pub fn value_root(&self, authority: &Value, authentication_version: Root) -> Result<Root> {
        Ok(self.root_for_genesis(authority::genesis(authority)?, authentication_version))
    }

    /// Compute the same SSZ root using the already validated Ethereum Genesis hash.
    pub fn root_for_genesis(&self, genesis: B256, authentication_version: Root) -> Root {
        use tree_hash::TreeHash;
        let value = AnchorValue {
            origin: Origin {
                number: self.number,
                time: self.time,
                execution: self.execution,
                state: self.state,
                genesis: genesis.0,
                authentication_version,
            },
            finalized: self.finalized,
            slot: self.slot,
            base_fee: self.base_fee.to_le_bytes(),
            blob_fee: self.blob_fee.to_le_bytes(),
            fork_version: self.fork_version,
        };
        value.tree_hash_root().0
    }
}

/// Who shows that an L1 source is finalized Ethereum history.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Finality {
    /// The light client of the authority: sync-committee signatures from its
    /// trusted checkpoint, and hash paths between successive sources.
    LightClient,

    /// The caller. Evidence is checked only for the association of its
    /// finalized header with an execution header and that header's fields
    /// ([`external`]): nothing here shows that the header is finalized, nor
    /// that its Beacon root is canonical at its slot. The caller must show,
    /// outside this crate, the whole of the History proof for every source it
    /// used
    /// ([proof.md §10.2](../../../docs/design/da-settlement/proof.md#102-history-facts-set)),
    /// under one authenticated finalized Beacon checkpoint of the authority's
    /// Ethereum, for example a registered history checkpoint:
    ///
    /// - that the Beacon block root of the source is canonical at its slot;
    /// - that the block of that root is associated with the completed
    ///   execution hash of the source;
    /// - that the History Facts it proves this for are exactly those the
    ///   replay collected: slot, Beacon block root and execution hash of
    ///   every source, under the same commitment.
    External,
}

impl Finality {
    /// The first source, from its evidence.
    pub fn anchor(self, auth: &Authority, evidence: &Value) -> Result<Anchor> {
        match self {
            Self::LightClient => auth.authenticate(evidence),
            Self::External => external(auth, evidence),
        }
    }

    /// A source after `parent`, from its History.
    pub fn successor(self, auth: &Authority, parent: &Anchor, history: &Value) -> Result<Anchor> {
        match self {
            Self::LightClient => auth.successor(parent, history),
            Self::External => {
                let child = external(auth, &history["Evidence"])?;
                ensure!(
                    child.slot > parent.slot && child.number > parent.number,
                    "non-advancing anchor"
                );
                Ok(child)
            }
        }
    }
}

/// The Anchor an evidence describes, without authenticating its finality: no
/// sync-committee signature, finality branch or trusted checkpoint is read.
/// The finalized header's body must prove the execution header's hash, and
/// the time and fee fields come from that execution header as in
/// [`authenticate`]. See [`Finality::External`] for what the caller owes.
pub fn external(auth: &Authority, e: &Value) -> Result<Anchor> {
    ensure!(e["light"]["version"] == GLOAS, "finalized fork");
    anchor_at(auth, e, &e["light"]["data"]["finalized_header"])
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn l1_byte_fields_require_one_lowercase_hex_prefix() {
        let decode = |s| bytes(&Value::from(s));
        assert_eq!(decode("0x00aF").unwrap(), [0, 0xaf]);
        assert!(decode("0x").unwrap().is_empty());
        for malformed in ["00af", "0X00af", "0x0x00af", "0x0X00af", "0x0"] {
            assert!(decode(malformed).is_err(), "{malformed}");
        }
    }

    #[test]
    fn committee_transition_requires_finality_in_its_period() {
        let first = MAINNET.slots_per_epoch * MAINNET.epochs_per_period;
        assert!(verify_committee_slots(first, 1, first, first + 1, first + 2, first + 3).is_ok());
        assert!(
            verify_committee_slots(first, 1, first - 1, first + 1, first + 2, first + 3).is_err()
        );
    }

    #[test]
    fn reject_legacy_execution_payload() -> Result<()> {
        let evidence: Value =
            serde_json::from_str(include_str!("../../../spec/genesis/evidence.json"))?;
        let mut header = evidence["light"]["data"]["finalized_header"].clone();
        executed_hash(&header)?;
        header["execution"] = serde_json::json!({});
        ensure!(executed_hash(&header).is_err(), "accepted mixed payload");
        Ok(())
    }

    #[test]
    fn execution_hash_preserves_wide_london_fees() -> Result<()> {
        // Metis go-ethereum types.Header.Hash on the same source header.
        let evidence: Value =
            serde_json::from_str(include_str!("../../../spec/genesis/evidence.json"))?;
        let mut h = evidence["header"].clone();
        assert_eq!(execution(&h)?.hash, fixed::<32>(&h["hash"])?);
        for bad in ["0x00", "0x01"] {
            h["baseFeePerGas"] = bad.into();
            assert!(execution(&h).is_err(), "{bad}");
        }
        h["baseFeePerGas"] = "0x0".into();
        assert_eq!(
            execution(&h)?.hash,
            hex!("15b5b14496bfb5231ef6d602c2d18d9c75064fef6042590f8e391ecff424e3cf")
        );
        h["baseFeePerGas"] = format!("0x{}", "ff".repeat(32)).into();
        let max_fee = execution(&h)?;
        assert_eq!(max_fee.base_fee, U256::MAX);
        assert_eq!(
            max_fee.hash,
            hex!("5a0a014b27ce196db070b42a00f6def337ff3c2bb982f82c53583c8750aea1fa")
        );
        h["baseFeePerGas"] = "0x10000000000000000".into();
        assert_eq!(
            execution(&h)?.hash,
            hex!("6723153d45b606efeb4d9180ef8aae19a19152b23359ec215338cd8cce9d615d")
        );
        h["blockAccessListHash"] = Value::Null;
        h["slotNumber"] = "0xc".into();
        assert!(execution(&h).is_err());
        h["blockAccessListHash"] = format!("0x{}", "00".repeat(32)).into();
        assert_eq!(
            execution(&h)?.hash,
            hex!("503fe5c4946ee637a0db04fb76571963e5a3ab94fdb5e279d883d1f37a0b35e6")
        );
        h["slotNumber"] = Value::Null;
        assert!(execution(&h).is_err());
        h["blockAccessListHash"] = Value::Null;
        assert!(execution(&h).is_err());
        for bad in ["0x", "0X12", "0x0x12", "0x-1", "12"] {
            assert!(quantity(&Value::from(bad)).is_err());
        }
        assert!(quantity(&Value::from(format!("0x1{}", "00".repeat(32)))).is_err());
        Ok(())
    }

    #[test]
    fn blob_fee_keeps_wide_intermediates() {
        // Arbitrary precision integer series, crossing 128 and 256 bits.
        for (excess, expected) in [
            (100, "26881063886385033622813949849277693891518911"),
            (
                177,
                "74149706136313717636432824801193834870097785191721245871950585387062543475577",
            ),
        ] {
            assert_eq!(
                blob_base_fee(NonZeroU64::MIN, excess).unwrap().to_string(),
                expected
            );
        }
        for (excess, reason) in [(178, "uint256 overflow"), (223, "blob fee overflow")] {
            assert_eq!(
                blob_base_fee(NonZeroU64::MIN, excess)
                    .unwrap_err()
                    .to_string(),
                reason
            );
        }
    }

    #[test]
    fn historical_blob_fee() {
        // Cancun expected values are from geth eip4844.TestCalcBlobFee.
        let mut auth: Value =
            serde_json::from_str(include_str!("../../../spec/genesis/authority.json")).unwrap();
        auth["chain"]["bpo3Time"] = 10.into();
        auth["chain"]["blobSchedule"]["bpo3"] = auth["chain"]["blobSchedule"]["cancun"].clone();
        let schedule = Authority::parse(&auth).unwrap().schedule;
        for (time, excess, expected) in [
            (9, 10 * 1024 * 1024, 8u64),
            (10, 10 * 1024 * 1024, 23),
            (10, 2314057, 1),
            (10, 2314058, 2),
        ] {
            assert_eq!(
                blob_base_fee(schedule.fraction_at(time).unwrap(), excess).unwrap(),
                U256::from(expected)
            );
        }
    }
}
