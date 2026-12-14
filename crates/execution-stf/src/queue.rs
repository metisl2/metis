//! Independent differential check of the full FundRewards prefix.
use super::{Profile, State, origin::system_call};
use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use anyhow::{Context, Result};
use eth_trie::Trie;
use revm::context::BlockEnv;
use serde::Deserialize;

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Queue {
    profile: B256,
    pre_root: B256,
    post_root: B256,
    #[serde(rename = "ChainID")]
    chain_id: u64,
    number: u64,
    slot: u64,
    timestamp: u64,
    gas_limit: u64,
    base_fee: U256,
    coinbase: Address,
    calls: Vec<Call>,
    nodes: Vec<Bytes>,
    codes: Vec<Bytes>,
}
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Call {
    to: Address,
    input: Bytes,
    output: Bytes,
    execution_gas: u64,
    state_gas: i64,
    pre_root: B256,
    post_root: B256,
}

#[test]
fn maximum_funded_prefix() -> Result<()> {
    let profile: Profile = serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
    let spec_id = profile.spec_id()?;
    let hub = profile.addresses["L2RequestHub"];
    let escrow = profile.addresses["L2DepositEscrow"];
    let gwei = U256::from(1_000_000_000);
    let manifest: serde_json::Value =
        serde_json::from_str(include_str!("../../../spec/genesis/manifest.json"))?;
    let validator: Address = serde_json::from_value(manifest["Validator"]["Beneficiary"].clone())?;
    assert_eq!(manifest["Economics"]["FixedRewardGwei"], 1);
    assert!(manifest["RewardPoolGwei"].as_u64().unwrap() >= 6);
    assert!(
        manifest["Sequencers"]
            .as_array()
            .unwrap()
            .iter()
            .all(|m| m["BidBalanceGwei"].as_u64().unwrap() >= 6)
    );
    for (raw, first) in [
        (
            include_str!("../../../spec/testvectors/origin-queue-minbond/4.queue.json"),
            31u64,
        ),
        (
            include_str!("../../../spec/testvectors/origin-queue-minbond/6.queue.json"),
            32u64,
        ),
    ] {
        let q: Queue = serde_json::from_str(raw)?;
        assert_eq!(q.profile, profile.id);
        let mut db = State::open(q.pre_root, q.nodes.clone(), q.codes.clone())?;
        let hub_storage = db.account(hub)?.context("missing Hub")?.storage_root;
        let node_count = q.nodes.len();
        let reduced: Vec<_> = q
            .nodes
            .into_iter()
            .filter(|node| keccak256(node) != hub_storage)
            .collect();
        assert_eq!(reduced.len() + 1, node_count);
        let mut missing = State::open(q.pre_root, reduced, q.codes)?;
        assert_eq!(
            db.account(escrow)?.context("missing escrow")?.balance,
            gwei * U256::from(17)
        );
        let block = BlockEnv {
            number: U256::from(q.number),
            beneficiary: q.coinbase,
            timestamp: U256::from(q.timestamp),
            gas_limit: q.gas_limit,
            basefee: q.base_fee.try_into()?,
            prevrandao: Some(B256::ZERO),
            slot_num: q.slot,
            ..Default::default()
        };
        let err = system_call(
            spec_id,
            &mut missing,
            block.clone(),
            q.chain_id,
            hub,
            q.calls[0].input.clone(),
        )
        .expect_err("dequeue opened an absent Hub storage root");
        assert!(
            format!("{err:#}").contains("invalid state root"),
            "unexpected dequeue failure: {err:#}"
        );
        assert_eq!(q.calls.len(), 17);
        for (index, c) in q.calls.into_iter().enumerate() {
            assert_eq!(db.materialize()?.root_hash()?, c.pre_root);
            if index == 0 {
                assert_eq!(c.to, hub);
                assert_eq!(c.input.as_ref(), &keccak256(b"dequeue()")[..4]);
            } else {
                assert_eq!(c.to, escrow);
                assert_eq!(c.input.len(), 164);
                assert_eq!(
                    &c.input[..4],
                    &keccak256(b"resolve(uint64,address,address,uint64,bool)")[..4]
                );
                assert_eq!(
                    U256::from_be_slice(&c.input[4..36]),
                    U256::from(first + index as u64 - 1)
                );
                assert_eq!(U256::from_be_slice(&c.input[100..132]), U256::from(1));
                assert_eq!(U256::from_be_slice(&c.input[132..]), U256::from(1));
            }
            let (exec, state, output) =
                system_call(spec_id, &mut db, block.clone(), q.chain_id, c.to, c.input)?;
            assert_eq!(
                (exec, state, output),
                (c.execution_gas, c.state_gas, c.output)
            );
            assert_eq!(db.materialize()?.root_hash()?, c.post_root);
            if index == 0 {
                // The fixed queue fixture bids one Gwei against a funded pool.
                db.adjust_balance(q.coinbase, gwei, true)?;
                db.adjust_balance(validator, gwei, true)?;
            } else {
                db.adjust_balance(escrow, gwei, false)?;
            }
        }
        assert_eq!(db.account(escrow)?.context("missing escrow")?.balance, gwei);
        assert_eq!(db.materialize()?.root_hash()?, q.post_root);
    }
    Ok(())
}
