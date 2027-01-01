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
    let genesis = metis_protocol::l1::authenticate(&authority, &json("evidence.json")?)?;
    let published = metis_protocol::l1::successor(&authority, &genesis, &json("1.history.json")?)?;
    let approved = json("approved-parent.json")?;
    let hash = |key: &str| serde_json::from_value::<B256>(approved[key].clone());
    let identity: crate::replay::GenesisIdentity = serde_json::from_value(manifest.clone())?;
    let rules = identity.protocol_version.rules()?;
    record.replay_inputs().verify_execution_time()?;
    let version = rules.auth_version.0;
    assert_eq!(
        hash("Published")?.0,
        published.value_root(&authority, version)?
    );
    assert_eq!(hash("Applied")?.0, genesis.value_root(&authority, version)?);
    // Neither CL-only retry has advanced Published. Verify each copy of B
    // against A, including the one actually published by this NORMAL.
    let plan = record.body.context.publication_plan;
    for name in ["2.history.json", "3.history.json", "4.history.json"] {
        let candidate = metis_protocol::l1::successor(&authority, &published, &json(name)?)?;
        assert_eq!(candidate.value_root(&authority, version)?, plan);
    }
    let ethereum: B256 = serde_json::from_value(authority["genesis"].clone())?;
    let mut projection = [0u8; 192];
    projection[24..32].copy_from_slice(&published.number.to_be_bytes());
    projection[56..64].copy_from_slice(&published.time.to_be_bytes());
    projection[64..96].copy_from_slice(&published.execution);
    projection[96..128].copy_from_slice(&published.state);
    projection[128..160].copy_from_slice(&ethereum.0);
    projection[160..].copy_from_slice(&version);
    let native = metis_protocol::native::NativeParent::open(
        metis_protocol::NetworkInstanceID(metis_protocol::Hash(record.header.network_instance_id)),
        metis_protocol::Hash(parent.consensus_root),
        &witness,
    )?;
    let da_price = native.price(&published);
    assert_eq!(record.body.da_gas_price, da_price);
    let penalty_gwei = native.penalty_gwei();
    let effects = native.apply(
        &record.replay_inputs(),
        Some(&record.key_reveal_witnesses),
        &[],
        metis_protocol::addresses::L2_REQUEST_HUB.into_array(),
        Some(plan),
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
        projection: Some(&projection),
        origin_storage_root: Some(hash("OriginStorageRoot")?),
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
