//! Parent L1Origin system call under the development execution profile.
use super::{Profile, State};
use alloy_primitives::{Address, B256, Bytes, TxKind, U256, keccak256};
use anyhow::{Context as _, Result, ensure};
use eth_trie::Trie;
use revm::{
    Context, ExecuteEvm, MainBuilder, MainContext,
    context::{BlockEnv, TxEnv},
    handler::{Handler, MainnetHandler, SYSTEM_ADDRESS, system_call::SYSTEM_MAX_SSTORES_PER_CALL},
    primitives::eip8037,
};
use serde::{Deserialize, Serialize};

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct OriginContext {
    pub profile: B256,
    pub pre_root: B256,
    pub origin_storage_root: B256,
    #[serde(rename = "ChainID")]
    pub chain_id: u64,
    pub number: u64,
    pub slot: u64,
    pub timestamp: u64,
    pub gas_limit: u64,
    pub base_fee: U256,
    pub coinbase: Address,
    pub random: B256,
    pub projection: Bytes,
}
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct OriginStatement {
    pub execution_gas: u64,
    pub state_gas: i64,
    #[serde(flatten)]
    pub context: OriginContext,
    pub post_root: B256,
}
#[derive(Clone, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct OriginWitness {
    pub nodes: Vec<Bytes>,
    pub codes: Vec<Bytes>,
}
#[derive(Clone, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct OriginInterval {
    pub public: OriginStatement,
    #[serde(flatten)]
    pub witness: OriginWitness,
}
pub fn execute(context: OriginContext, witness: OriginWitness) -> Result<OriginStatement> {
    let profile: Profile = serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
    let spec_id = profile.spec_id()?;
    ensure!(
        context.profile == profile.id,
        "unsupported execution profile"
    );
    let origin = profile.addresses["L1Origin"];
    let mut db = State::open(context.pre_root, witness.nodes, witness.codes)?;
    let acc = db.account(origin)?.context("missing L1Origin")?;
    ensure!(
        acc.storage_root == context.origin_storage_root,
        "L1Origin mirror differs"
    );
    let mut public = OriginStatement {
        post_root: context.pre_root,
        context,
        execution_gas: 0,
        state_gas: 0,
    };
    let p = &public.context;
    if p.projection.is_empty() {
        return Ok(public);
    }
    ensure!(
        p.projection.len() == 6 * 32,
        "invalid origin projection length"
    );
    let mut data =
        keccak256(b"setOrigin((uint64,uint64,bytes32,bytes32,bytes32,bytes32))")[..4].to_vec();
    data.extend_from_slice(&p.projection);
    let block = BlockEnv {
        number: U256::from(p.number),
        beneficiary: p.coinbase,
        timestamp: U256::from(p.timestamp),
        gas_limit: p.gas_limit,
        basefee: p.base_fee.try_into()?,
        prevrandao: Some(p.random),
        slot_num: p.slot,
        ..Default::default()
    };
    let (regular, state, _) =
        system_call(spec_id, &mut db, block, p.chain_id, origin, data.into())?;
    public.execution_gas = regular;
    public.state_gas = state;
    public.post_root = db.materialize()?.root_hash()?;
    Ok(public)
}
pub(super) fn system_call(
    spec_id: super::SpecId,
    db: &mut State,
    block: BlockEnv,
    chain_id: u64,
    target: Address,
    data: Bytes,
) -> Result<(u64, i64, Bytes)> {
    const EXECUTION_BUDGET: u64 = 5_000_000;
    const STATE_BUDGET: u64 =
        SYSTEM_MAX_SSTORES_PER_CALL * eip8037::SSTORE_SET_BYTES * eip8037::CPSB_GLAMSTERDAM;
    let tx = TxEnv::builder()
        .caller(SYSTEM_ADDRESS)
        .kind(TxKind::Call(target))
        .data(data)
        .gas_limit(EXECUTION_BUDGET + STATE_BUDGET)
        .build()?;
    let mut evm = Context::mainnet()
        .modify_cfg_chained(|cfg| {
            cfg.set_spec_and_mainnet_gas_params(spec_id);
            cfg.chain_id = chain_id;
            cfg.tx_gas_limit_cap = Some(EXECUTION_BUDGET);
        })
        .with_block(block)
        .with_tx(tx)
        .with_db(&mut *db)
        .build_mainnet();
    let result = MainnetHandler::<
        _,
        revm::context_interface::result::EVMError<super::ErasedError>,
        _,
    >::default()
    .run_system_call(&mut evm)?;
    ensure!(result.is_success(), "system call failed");
    let regular = result.gas().block_regular_gas_used();
    let state = result.gas().block_state_gas_used().try_into()?;
    let output = result.into_output().context("missing system call output")?;
    let changes = evm.finalize();
    db.commit(changes)?;
    Ok((regular, state, output))
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn eviction_with_max_requests_and_minbond() -> Result<()> {
        for raw in [
            include_str!("../../../spec/testvectors/origin-queue-minbond/4.origin.json"),
            include_str!("../../../spec/testvectors/origin-queue-minbond/6.origin.json"),
        ] {
            let sample: OriginInterval = serde_json::from_str(raw)?;
            let p = sample.public;
            assert_eq!((p.execution_gas, p.state_gas), (92_749, 97_920));
            assert_eq!(execute(p.context.clone(), sample.witness)?, p);
        }
        Ok(())
    }
    #[test]
    fn fulu_parent_projection() -> Result<()> {
        for (encoded, public, updated) in [
            (
                include_str!("../../../spec/testvectors/origin-interval/1.json"),
                include_str!("../../../spec/testvectors/origin-interval/1.public.json"),
                false,
            ),
            (
                include_str!("../../../spec/testvectors/origin-interval/4.json"),
                include_str!("../../../spec/testvectors/origin-interval/4.public.json"),
                true,
            ),
        ] {
            let sample: OriginInterval = serde_json::from_str(encoded)?;
            assert_eq!(
                sample.public,
                serde_json::from_str::<OriginStatement>(public).unwrap()
            );
            let expected = sample.public;
            let ctx = expected.context.clone();
            assert_eq!(ctx.pre_root != expected.post_root, updated);
            assert_eq!(execute(ctx.clone(), sample.witness.clone())?, expected);
            let mut wrong = ctx.clone();
            wrong.origin_storage_root = B256::ZERO;
            assert!(execute(wrong, sample.witness.clone()).is_err());
            if updated {
                let mut missing = sample.witness;
                missing.codes.clear();
                assert!(execute(ctx, missing).is_err());
            }
        }
        Ok(())
    }
}
