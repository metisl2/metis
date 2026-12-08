//! Execute the NORMAL between the two CL-only outcomes after snapshot installation.
use super::normal::{Context, execute};
use alloy_primitives::B256;
use metis_protocol::normal::{Head, Input, ReplayRecord, WitnessSections};
use ssz::Decode;
use std::{fs, path::PathBuf};

#[test]
#[ignore = "requires a finalized snapshot recovery archive"]
fn finalized_snapshot_normal() -> anyhow::Result<()> {
    let dir = PathBuf::from(std::env::var("METIS_MIXED_HISTORY")?);
    let manifest: serde_json::Value =
        serde_json::from_str(include_str!("../../../spec/genesis/manifest.json"))?;
    let anchor: serde_json::Value = serde_json::from_slice(&fs::read(dir.join("accepted.json"))?)?;
    let record = ReplayRecord::from_ssz_bytes(&fs::read(dir.join("4.ssz"))?).unwrap();
    let input = Input::from_ssz_bytes(&record.original_input).unwrap();
    assert!(input.transactions.is_empty());
    let parent_hash = serde_json::from_value(anchor["verified"]["ExecutionHash"].clone())?;
    assert_eq!(B256::from(record.open.parent.execution_hash), parent_hash);
    let parent_root: B256 = serde_json::from_value(anchor["verified"]["ExecutionRoot"].clone())?;
    assert_eq!(B256::from(record.open.parent.execution_root), parent_root);
    let witness = fs::read(dir.join("4.witness.rlp"))?;
    let parent: Head = alloy_rlp::decode_exact(WitnessSections::decode(&witness)?.head)?;
    assert_eq!(parent.h, 3);
    assert_eq!(parent.execution_root, parent_root.0);
    let ctx = Context {
        outbox_domain: None,
        parent_hash,
        execution_hash: record.header.execution_hash.into(),
        chain_id: manifest["ChainID"].as_u64().unwrap(),
        execution_genesis: manifest["ExecutionGenesisHeight"].as_u64().unwrap_or(0),
        da_price: record.body.da_gas_price,
        upgrades: [0, 0],
        release_code: &[],
        projection: None,
        origin_storage_root: None,
        withdrawals: &[],
        key_reveal_bytes: &[],
        deposit_outcomes: &[],
        penalty_gwei: manifest["Economics"]["SlashGwei"].as_u64().unwrap(),
    };
    let public = execute(ctx, &fs::read(dir.join("4.header.rlp"))?, &[], &witness)?;
    let el: alloy_consensus::Header = alloy_rlp::decode_exact(fs::read(dir.join("4.header.rlp"))?)?;
    assert_eq!(public.post_root, el.state_root);
    assert_eq!(public.execution_gas, 0);
    Ok(())
}
