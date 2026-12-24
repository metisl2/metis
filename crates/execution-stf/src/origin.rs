//! Parent L1Origin system call for an authenticated execution interval.
use super::{BlockEnv, ProtocolVersion, State, spec_id};
use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use anyhow::{Context as _, Result, ensure};
use eth_trie::Trie;
use evm2::evm::SystemTx;
use serde::{Deserialize, Serialize};

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct OriginContext {
    pub protocol_version: ProtocolVersion,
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
/// The caller authenticates the network, execution timestamp, pre-root and
/// parent projection against the NORMAL Open and historical execution header.
pub fn execute(
    network_instance_id: B256,
    context: OriginContext,
    witness: OriginWitness,
) -> Result<OriginStatement> {
    execute_with_schedule(
        metis_protocol::ReplaySchedule::client(network_instance_id),
        context,
        witness,
    )
}

/// The State task supplies the same verified network and prefix used by NORMAL.
pub fn execute_with_schedule(
    schedule: metis_protocol::ReplaySchedule<'_>,
    context: OriginContext,
    witness: OriginWitness,
) -> Result<OriginStatement> {
    let rules = schedule.open_rules(context.timestamp)?;
    ensure!(
        context.protocol_version == rules.protocol_version,
        "unexpected Origin protocol version"
    );
    let spec_id = spec_id(rules)?;
    let origin = metis_protocol::addresses::L1_ORIGIN;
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
        gas_limit: U256::from(p.gas_limit),
        basefee: U256::from(u64::try_from(p.base_fee)?),
        prevrandao: U256::ZERO,
        slot_num: U256::from(p.slot),
        ..Default::default()
    };
    let (regular, state, _) =
        system_call(spec_id, &mut db, block, p.chain_id, origin, data.into())?;
    public.execution_gas = regular;
    public.state_gas = state;
    public.post_root = db.materialize()?.root_hash()?;
    Ok(public)
}

pub(super) const EXECUTION_BUDGET: u64 = 5_000_000;

pub(super) fn system_call(
    spec_id: super::SpecId,
    db: &mut State,
    block: BlockEnv,
    chain_id: u64,
    target: Address,
    data: Bytes,
) -> Result<(u64, i64, Bytes)> {
    // SystemTx adds the Amsterdam state reservoir on top of this execution cap.
    let tx = SystemTx::new(target, data).with_gas_limit(EXECUTION_BUDGET);
    let executed = super::evm(db, spec_id, chain_id, block)
        .system_call(tx)?
        .detach();
    let result = executed.result;
    ensure!(result.is_success(), "system call failed");
    let regular = result.execution_gas_spent();
    let state = result.state_gas_spent().try_into()?;
    let output = result.output;
    db.commit(executed.pending_state)?;
    Ok((regular, state, output))
}
#[cfg(test)]
mod tests {
    use super::*;
    fn network() -> B256 {
        serde_json::from_str::<crate::replay::GenesisIdentity>(include_str!(
            "../../../spec/genesis/manifest.json"
        ))
        .unwrap()
        .instance
    }
    #[test]
    fn eviction_with_max_requests_and_minbond() -> Result<()> {
        for raw in [
            include_str!("../../../spec/testvectors/origin-queue-minbond/4.origin.json"),
            include_str!("../../../spec/testvectors/origin-queue-minbond/6.origin.json"),
        ] {
            let sample: OriginInterval = serde_json::from_str(raw)?;
            let p = sample.public;
            assert_eq!((p.execution_gas, p.state_gas), (91_694, 97_920));
            assert_eq!(execute(network(), p.context.clone(), sample.witness)?, p);
        }
        Ok(())
    }
    #[test]
    fn gloas_parent_projection() -> Result<()> {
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
            assert_eq!(
                execute(network(), ctx.clone(), sample.witness.clone())?,
                expected
            );
            let mut wrong = ctx.clone();
            wrong.protocol_version = ProtocolVersion(2);
            assert!(execute(network(), wrong, sample.witness.clone()).is_err());
            let mut wrong = ctx.clone();
            wrong.origin_storage_root = B256::ZERO;
            assert!(execute(network(), wrong, sample.witness.clone()).is_err());
            if updated {
                let mut missing = sample.witness;
                missing.codes.clear();
                assert!(execute(network(), ctx, missing).is_err());
            }
        }
        Ok(())
    }
}
