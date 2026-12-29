//! Execute the NORMAL between the two CL-only outcomes after snapshot installation.
use super::normal::{Context, execute};
use alloy_primitives::{B256, Bytes, keccak256};
use metis_protocol::normal::{Head, Input, ReplayRecord, WitnessSections};
use ssz::Decode;
use std::{fs, path::PathBuf};

#[test]
#[ignore = "requires a finalized snapshot recovery archive"]
fn finalized_snapshot_normal() -> anyhow::Result<()> {
    let dir = PathBuf::from(std::env::var("METIS_MIXED_HISTORY")?);
    let json = |name| -> anyhow::Result<serde_json::Value> {
        Ok(serde_json::from_slice(&fs::read(dir.join(name))?)?)
    };
    let manifest = json("manifest.json")?;
    let anchor: serde_json::Value = serde_json::from_slice(&fs::read(dir.join("accepted.json"))?)?;
    let record = ReplayRecord::from_ssz_bytes(&fs::read(dir.join("4.ssz"))?).unwrap();
    let input = Input::from_ssz_bytes(&record.original_input).unwrap();
    let transactions: Vec<_> = input
        .transactions
        .iter()
        .map(|raw| Bytes::copy_from_slice(raw))
        .collect();
    let parent_hash = serde_json::from_value(anchor["verified"]["ExecutionHash"].clone())?;
    assert_eq!(
        B256::from(record.body.context.parent.execution_hash),
        parent_hash
    );
    let parent_root: B256 = serde_json::from_value(anchor["verified"]["ExecutionRoot"].clone())?;
    assert_eq!(
        B256::from(record.body.context.parent.execution_root),
        parent_root
    );
    let witness = fs::read(dir.join("4.witness.rlp"))?;
    let parent: Head = alloy_rlp::decode_exact(WitnessSections::decode(&witness)?.head)?;
    assert_eq!(parent.h, 3);
    assert_eq!(parent.execution_root, parent_root.0);
    let authority = metis_protocol::l1::decode_authority(&fs::read(dir.join("authority.json"))?)?;
    let source = metis_protocol::l1::authenticate(&authority, &json("evidence.json")?)?;
    let identity: crate::replay::GenesisIdentity = serde_json::from_value(manifest.clone())?;
    let rules = identity.protocol_version.rules()?;
    record.replay_inputs().verify_execution_time()?;
    assert_eq!(
        record.body.context.publication_plan,
        source.value_root(&authority, rules.auth_version.0)?
    );
    let native = metis_protocol::native::NativeParent::open(
        metis_protocol::NetworkInstanceID(metis_protocol::Hash(record.header.network_instance_id)),
        metis_protocol::Hash(parent.consensus_root),
        &witness,
    )?;
    let da_price = native.price(&source);
    let penalty_gwei = native.penalty_gwei();
    let effects = native.apply(
        &record.replay_inputs(),
        Some(&record.key_reveal_witnesses),
        &[],
        metis_protocol::addresses::L2_REQUEST_HUB.into_array(),
        None,
        None,
    )?;
    assert_eq!(effects.root.0, record.header.consensus_root);
    assert_eq!(
        effects.rewards.bid_gwei,
        record.body.auction().unwrap().bid.amount
    );
    assert!(effects.withdrawals.is_empty());
    let ctx = Context {
        schedule: metis_protocol::ReplaySchedule::client(identity.instance),
        outbox_domain: None,
        parent_hash,
        execution_hash: record.header.execution_hash.into(),
        chain_id: manifest["ChainID"].as_u64().unwrap(),
        execution_genesis: manifest["ExecutionGenesisHeight"].as_u64().unwrap_or(0),
        da_price,
        projection: None,
        origin_storage_root: None,
        withdrawals: &effects.withdrawals,
        key_reveal_bytes: &[],
        rewards: effects.rewards,
        consumed: effects.consumed,
        identities: &effects.identities,
        deposit_outcomes: &effects.deposit_outcomes,
        key_reveal_fees: &effects.key_reveal_fees,
        penalty_gwei,
    };
    let header = fs::read(dir.join("4.header.rlp"))?;
    let public = execute(ctx, &header, &transactions, &witness)?;
    let el: alloy_consensus::Header = alloy_rlp::decode_exact(header)?;
    assert_eq!(public.post_root, el.state_root);
    assert_eq!(public.execution_gas.max(public.state_gas), el.gas_used);
    let receipts: Vec<Bytes> = serde_json::from_value(json("4.receipts.json")?)?;
    assert_eq!(public.results.len(), receipts.len());
    for (result, receipt) in public.results.iter().zip(receipts) {
        assert_eq!(result.receipt_hash, keccak256(receipt));
    }
    Ok(())
}
