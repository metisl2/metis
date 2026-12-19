//! Fulu and Gloas source verification for V1. JSON inputs use
//! Beacon API light-client objects and execution RPC header fields.
use crate::keccak256;
use alloy_consensus::Header;
use alloy_primitives::{Bytes, U256, U512, hex};
use anyhow::{Context, Result, ensure};
use blst::{
    BLST_ERROR,
    min_pk::{PublicKey, Signature},
};
use serde_json::Value;
use sha2::{Digest, Sha256};
use std::{cmp::Ordering, fmt};

pub mod history;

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
const FINALIZED_ROOT_GINDEX: usize = 169;
const CURRENT_COMMITTEE_GINDEX: usize = 86;
const NEXT_COMMITTEE_GINDEX: usize = 87;
const PAYLOAD_GINDEX: u64 = 25;
const GLOAS: &str = "gloas";
const GLOAS_FINALIZED_ROOT: usize = 735;
const GLOAS_NEXT_COMMITTEE: usize = 2946;
const GLOAS_PARENT_HASH: usize = 2856;
const DENEB_BLOCK_HASH: usize = 812;
const FULU: &str = "fulu";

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
fn executed_hash(header: &Value, wire: &str, historical: &str) -> Result<Root> {
    if wire == GLOAS {
        let hash = fixed(&header["execution_block_hash"])?;
        ensure!(
            header.get("execution").is_none()
                && list(&header["execution_branch"])?.len() == GLOAS_PARENT_HASH.ilog2() as usize,
            "invalid Gloas execution proof"
        );
        let index = if historical == GLOAS {
            GLOAS_PARENT_HASH
        } else {
            DENEB_BLOCK_HASH
        };
        state_branch(
            hash,
            &header["execution_branch"],
            index,
            fixed(&header["beacon"]["body_root"])?,
        )?;
        return Ok(hash);
    }
    ensure!(
        wire == FULU && historical == FULU && header["execution_block_hash"].is_null(),
        "wrong execution proof format"
    );
    let p = &header["execution"];
    let extra = bytes(&p["extra_data"])?;
    ensure!(extra.len() <= 32, "extra_data");
    let fee = text(&p["base_fee_per_gas"])?;
    ensure!(
        !fee.is_empty() && fee.bytes().all(|b| b.is_ascii_digit()),
        "invalid decimal base fee"
    );
    let roots = [
        fixed(&p["parent_hash"])?,
        chunks(&fixed::<20>(&p["fee_recipient"])?),
        fixed(&p["state_root"])?,
        fixed(&p["receipts_root"])?,
        chunks(&fixed::<256>(&p["logs_bloom"])?),
        fixed(&p["prev_randao"])?,
        word(num(&p["block_number"])?),
        word(num(&p["gas_limit"])?),
        word(num(&p["gas_used"])?),
        word(num(&p["timestamp"])?),
        pair(chunks(&extra), word(extra.len() as u64)),
        U256::from_str_radix(fee, 10)?.to_le_bytes(),
        fixed(&p["block_hash"])?,
        fixed(&p["transactions_root"])?,
        fixed(&p["withdrawals_root"])?,
        word(num(&p["blob_gas_used"])?),
        word(num(&p["excess_blob_gas"])?),
    ];
    branch(
        container(&roots),
        list(&header["execution_branch"])?,
        PAYLOAD_GINDEX,
        fixed(&header["beacon"]["body_root"])?,
    )?;
    fixed(&p["block_hash"])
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
    slot: Option<u64>,
    base_fee: U256,
    excess_blob_gas: u64,
}

fn execution(h: &Value) -> Result<ExecutionHeader> {
    let amsterdam = !h["blockAccessListHash"].is_null();
    ensure!(
        amsterdam == !h["slotNumber"].is_null(),
        "incomplete Amsterdam header"
    );
    let base_fee = quantity(&h["baseFeePerGas"])?;
    let excess_blob_gas = quantity(&h["excessBlobGas"])?.try_into()?;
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
        requests_hash: Some(fixed::<32>(&h["requestsHash"])?.into()),
        block_access_list_hash: if amsterdam {
            Some(fixed::<32>(&h["blockAccessListHash"])?.into())
        } else {
            None
        },
        slot_number: if amsterdam {
            Some(quantity(&h["slotNumber"])?.try_into()?)
        } else {
            None
        },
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
        slot: header.slot_number,
        base_fee,
        excess_blob_gas,
    })
}

#[derive(Debug, PartialEq, Eq)]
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
/// Verify the complete finalized Fulu association at the selected trusted checkpoint.
pub fn authenticate(auth: &Value, e: &Value) -> Result<Anchor> {
    let preset = match auth.get("preset") {
        None => &MAINNET,
        Some(v) if v == "mainnet" => &MAINNET,
        Some(v) if v == "minimal" => &MINIMAL,
        _ => anyhow::bail!("unsupported Beacon preset"),
    };
    let period_slots = preset.slots_per_epoch * preset.epochs_per_period;
    let config = &auth["chain"];
    let genesis = &auth["beaconGenesis"];
    ensure!(
        config["chainId"] == 754157 && num(&auth["fuluEpoch"])? == 0,
        "unsupported chain"
    );
    let fork = fixed::<4>(&auth["lightClient"]["ForkVersion"])?;
    ensure!(fork == [6, 11, 129, 237], "unsupported fork");
    let epoch = num(&auth["gloasEpoch"])?;
    let genesis_time = num(&genesis["genesis_time"])?;
    ensure!(
        config["osakaTime"]
            .as_u64()
            .is_some_and(|t| t <= genesis_time),
        "Fulu genesis requires Osaka execution"
    );
    let duration = auth["slotSeconds"].as_u64().context("slot duration")?;
    ensure!(matches!(duration, 2 | 3), "slot duration");
    if epoch != u64::MAX {
        let activation = epoch
            .checked_mul(preset.slots_per_epoch * duration)
            .and_then(|t| t.checked_add(genesis_time))
            .context("Gloas time")?;
        ensure!(
            epoch > 0
                && fixed::<4>(&auth["lightClient"]["GloasVersion"])? == [7, 11, 129, 237]
                && config["amsterdamTime"].as_u64() == Some(activation),
            "Gloas schedule"
        );
    } else {
        ensure!(config["amsterdamTime"].is_null(), "Amsterdam without Gloas");
    }
    let fork_at = |slot: u64| {
        if slot / preset.slots_per_epoch >= epoch {
            GLOAS
        } else {
            FULU
        }
    };
    let supports_wire =
        |wire: &Value, slot: u64| wire == fork_at(slot) || (wire == GLOAS && epoch != u64::MAX);
    let domain = |signature_slot: u64| -> Result<Root> {
        let version = if fork_at(signature_slot.checked_sub(1).context("signature slot")?) == GLOAS
        {
            fixed(&auth["lightClient"]["GloasVersion"])?
        } else {
            fork
        };
        let mut domain = [0; 32];
        domain[0] = 7;
        domain[4..].copy_from_slice(
            &pair(
                chunks(&version),
                fixed(&genesis["genesis_validators_root"])?,
            )[..28],
        );
        Ok(domain)
    };
    let genesis_header = execution(&e["executionGenesis"])?;
    ensure!(
        genesis_header.hash == fixed::<32>(&auth["genesis"])? && genesis_header.number == 0,
        "execution genesis"
    );
    let boot = &e["bootstrap"]["data"];
    let start = &boot["header"]["beacon"];
    let checkpoint = beacon(start)?;
    ensure!(
        supports_wire(&e["bootstrap"]["version"], num(&start["slot"])?)
            && fork_at(num(&start["slot"])?) == FULU
            && checkpoint == fixed::<32>(&auth["lightClient"]["Checkpoint"])?,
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
        let historical = fork_at(num(&h["slot"])?);
        ensure!(
            supports_wire(&wrapper["version"], num(&h["slot"])?),
            "committee fork"
        );
        verify_committee_slots(
            period_slots,
            period,
            num(&f["slot"])?,
            num(&h["slot"])?,
            num(&u["signature_slot"])?,
            target,
        )?;
        attest(
            u,
            keys,
            domain(num(&u["signature_slot"])?)?,
            preset.committee_size,
        )?;
        let root = fixed(&h["state_root"])?;
        state_branch(
            beacon(f)?,
            &u["finality_branch"],
            if historical == GLOAS {
                GLOAS_FINALIZED_ROOT
            } else {
                FINALIZED_ROOT_GINDEX
            },
            root,
        )?;
        keys = &u["next_sync_committee"];
        state_branch(
            committee(keys, preset.committee_size)?,
            &u["next_sync_committee_branch"],
            if historical == GLOAS {
                GLOAS_NEXT_COMMITTEE
            } else {
                NEXT_COMMITTEE_GINDEX
            },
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
        supports_wire(&e["light"]["version"], observed)
            && period == target / period_slots
            && target > observed
            && observed >= slot
            && (slot > num(&start["slot"])?
                || (slot == num(&start["slot"])? && finalized == checkpoint)),
        "finalized slots"
    );
    attest(d, keys, domain(target)?, preset.committee_size)?;
    state_branch(
        finalized,
        &d["finality_branch"],
        if fork_at(observed) == GLOAS {
            GLOAS_FINALIZED_ROOT
        } else {
            FINALIZED_ROOT_GINDEX
        },
        fixed(&h["beacon"]["state_root"])?,
    )?;
    let wire = text(&e["light"]["version"])?;
    executed_hash(h, wire, fork_at(observed))?;
    let executed = executed_hash(f, wire, fork_at(slot))?;
    let el = execution(&e["header"])?;
    ensure!(el.hash == executed, "execution block hash");
    let time = el.time;
    let elapsed = time
        .checked_sub(genesis_time)
        .context("execution timestamp")?;
    let el_slot = elapsed / duration;
    ensure!(
        elapsed.is_multiple_of(duration)
            && if fork_at(slot) == GLOAS {
                el_slot < slot
            } else {
                el_slot == slot
            },
        "execution timestamp"
    );
    let amsterdam = config["amsterdamTime"].as_u64().is_some_and(|t| t <= time);
    ensure!(
        config["osakaTime"].as_u64().is_some_and(|t| t <= time)
            && el.slot == amsterdam.then_some(el_slot),
        "execution fork"
    );
    let blob_fee = blob_base_fee(config, time, el.excess_blob_gas)?;
    Ok(Anchor {
        finalized,
        fork_version: if fork_at(slot) == GLOAS {
            fixed(&auth["lightClient"]["GloasVersion"])?
        } else {
            fork
        },
        slot,
        execution: el.hash,
        number: el.number,
        state: el.state,
        time,
        base_fee: el.base_fee,
        blob_fee,
    })
}
fn blob_base_fee(config: &Value, time: u64, excess: u64) -> Result<U256> {
    let mut schedule = None;
    for name in ["cancun", "prague", "bpo1", "bpo2", "bpo3", "bpo4", "bpo5"] {
        if config[format!("{name}Time")]
            .as_u64()
            .is_some_and(|t| t <= time)
            && !config["blobSchedule"][name].is_null()
        {
            schedule = Some(&config["blobSchedule"][name]);
        }
    }
    let s = schedule.context("blob schedule")?;
    ensure!(s["max"].as_u64().unwrap_or(0) > 0, "no blobs");
    let den = s["baseFeeUpdateFraction"]
        .as_u64()
        .context("blob fee fraction")?;
    ensure!(den != 0, "zero fraction");
    // The running sum is bounded by a uint256 fee times a uint64
    // denominator. Multiplying a term by excess needs up to 384 bits.
    let den = U512::from(den);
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
    advancing_anchor(auth, parent, history)?.context("non-advancing anchor")
}

/// Authenticate a later Beacon observation. A repeated EL block leaves the
/// published Anchor intact after the Beacon ancestry has been checked.
pub fn advancing_anchor(auth: &Value, parent: &Anchor, history: &Value) -> Result<Option<Anchor>> {
    let evidence = &history["Evidence"];
    let child = authenticate(auth, evidence)?;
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

impl Anchor {
    /// SSZ root of the native source record (namespace 9).
    pub fn value_root(&self, authority: &Value, authentication_version: Root) -> Result<Root> {
        let projection = container(&[
            word(self.number),
            word(self.time),
            self.execution,
            self.state,
            fixed(&authority["genesis"])?,
            authentication_version,
        ]);
        Ok(container(&[
            projection,
            self.finalized,
            word(self.slot),
            self.base_fee.to_le_bytes(),
            self.blob_fee.to_le_bytes(),
            chunks(&self.fork_version),
        ]))
    }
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
    fn fulu_base_fee_requires_decimal_digits() -> Result<()> {
        let evidence: Value =
            serde_json::from_str(include_str!("../../../spec/genesis/evidence.json"))?;
        let mut header = evidence["light"]["data"]["finalized_header"].clone();
        executed_hash(&header, FULU, FULU)?;
        for bad in ["", "_", "0_0", "0x0"] {
            header["execution"]["base_fee_per_gas"] = bad.into();
            assert_eq!(
                executed_hash(&header, FULU, FULU).unwrap_err().to_string(),
                "invalid decimal base fee"
            );
        }
        Ok(())
    }

    #[test]
    fn execution_hash_preserves_wide_london_fees() -> Result<()> {
        // geth v1.17.11 types.Header.Hash on the same source header.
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
            hex!("4aab7caa83ce8753beb4d51c70a40f775371154c3f34c7c155c589ea705d6ab3")
        );
        h["baseFeePerGas"] = format!("0x{}", "ff".repeat(32)).into();
        let max_fee = execution(&h)?;
        assert_eq!(max_fee.base_fee, U256::MAX);
        assert_eq!(
            max_fee.hash,
            hex!("247c34d2ad9645418b6450a75c15277d3ed705bcb534a46d94ebd519d18d749b")
        );
        h["baseFeePerGas"] = "0x10000000000000000".into();
        assert_eq!(
            execution(&h)?.hash,
            hex!("bfe77c6c4a7957cde6926159666543677038907d4a4c84ed8774363294cc8a33")
        );
        h["slotNumber"] = "0xc".into();
        assert!(execution(&h).is_err());
        h["blockAccessListHash"] = format!("0x{}", "00".repeat(32)).into();
        assert_eq!(
            execution(&h)?.hash,
            hex!("29885b41e012333722937f9bb1e07de6944a9e058a67f85cce9db09fd7a5efc5")
        );
        h["slotNumber"] = Value::Null;
        assert!(execution(&h).is_err());
        for bad in ["0x", "0X12", "0x0x12", "0x-1", "12"] {
            assert!(quantity(&Value::from(bad)).is_err());
        }
        assert!(quantity(&Value::from(format!("0x1{}", "00".repeat(32)))).is_err());
        Ok(())
    }

    #[test]
    fn blob_fee_keeps_wide_intermediates() {
        let config = serde_json::json!({"cancunTime":0,"blobSchedule":{"cancun":{"max":6,"baseFeeUpdateFraction":1}}});
        // Arbitrary precision integer series, crossing 128 and 256 bits.
        for (excess, expected) in [
            (100, "26881063886385033622813949849277693891518911"),
            (
                177,
                "74149706136313717636432824801193834870097785191721245871950585387062543475577",
            ),
        ] {
            assert_eq!(
                blob_base_fee(&config, 0, excess).unwrap().to_string(),
                expected
            );
        }
        for (excess, reason) in [(178, "uint256 overflow"), (223, "blob fee overflow")] {
            assert_eq!(
                blob_base_fee(&config, 0, excess).unwrap_err().to_string(),
                reason
            );
        }
    }

    #[test]
    fn historical_blob_fee() {
        // Cancun expected values are from geth eip4844.TestCalcBlobFee.
        let mut config = serde_json::json!({"cancunTime":0,"pragueTime":0,"blobSchedule":{"cancun":{"max":6,"baseFeeUpdateFraction":3338477},"prague":{"max":9,"baseFeeUpdateFraction":5007716}},"bpo1Time":10});
        config["blobSchedule"]["bpo1"] = config["blobSchedule"]["cancun"].clone();
        for (time, excess, expected) in [
            (9, 10 * 1024 * 1024, 8u64),
            (10, 10 * 1024 * 1024, 23),
            (10, 2314057, 1),
            (10, 2314058, 2),
        ] {
            assert_eq!(
                blob_base_fee(&config, time, excess).unwrap(),
                U256::from(expected)
            );
        }
    }
}
