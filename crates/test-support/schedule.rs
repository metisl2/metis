//! Shared test inputs for the independently executed native and EL histories.
use super::{Head, ProtocolRules, ProtocolVersion, ReplayRecord, RolePayments, Schedule};
use alloy_primitives::{Address, B256, Bytes, b256, keccak256};
use anyhow::Result;
use flate2::read::GzDecoder;
use serde_json::Value;

pub struct Release {
    pub instance: B256,
    pub schedule: Schedule,
    pub rules: Vec<ProtocolRules>,
    pub steps: Vec<Value>,
    pub rewards: RolePayments,
}

impl Release {
    /// This two-Open fixture activates V2 exactly at H2. Reconstruct the
    /// Guest prefix from the record, independently of the approved V3 plan.
    pub fn witness_prefix(&self, genesis_time: u64, record: &ReplayRecord) -> Result<Schedule> {
        let initial = self.schedule.initial_version();
        let mut upgrades = vec![];
        if record.body.context.protocol_version != initial {
            upgrades.push(super::ProtocolUpgrade {
                timestamp: record.body.context.execution_time,
                version: record.body.context.protocol_version,
            });
        }
        Schedule::new(initial, genesis_time, upgrades)
    }
}

pub fn head(data: &Value) -> Result<Head> {
    let root = |name: &str| serde_json::from_value::<B256>(data[name].clone()).map(|h| h.0);
    Ok(Head {
        h: data["H"].as_u64().unwrap(),
        e: data["E"].as_u64().unwrap(),
        time: data["Time"].as_u64().unwrap(),
        block_id: root("BlockID")?,
        consensus_root: root("ConsensusRoot")?,
        execution_hash: root("ExecutionHash")?,
        execution_root: root("ExecutionRoot")?,
    })
}

pub fn bytes(field: &Value) -> Result<Bytes> {
    Ok(serde_json::from_value(field.clone())?)
}

pub fn load() -> Result<Release> {
    let archive = include_bytes!("../../spec/testvectors/schedule-history.json.gz");
    let data: Value = serde_json::from_reader(GzDecoder::new(&archive[..]))?;
    let mut next = ProtocolVersion::V1.rules()?.clone();
    next.protocol_version = ProtocolVersion(2);
    next.enrollment_algorithms = &[];
    next.da_envelope_units += 1;
    let release = history(data, vec![next])?;
    assert_eq!(release.steps.len(), 2);
    let first = head(&release.steps[0]["Head"])?;
    assert_eq!(
        release.schedule.next_upgrade(first.time).unwrap().timestamp,
        first.time + 10
    );
    Ok(release)
}

#[derive(Clone)]
pub struct ForkCode {
    pub hub: [Bytes; 2],
    pub escrow: Bytes,
}

pub fn predeploy_fork() -> Result<(Release, ForkCode)> {
    let archive = include_bytes!("../../spec/testvectors/predeploy-fork.json.gz");
    let data: Value = serde_json::from_reader(GzDecoder::new(&archive[..]))?;
    let code = ForkCode {
        hub: [
            bytes(&data["HubRuntimes"][0])?,
            bytes(&data["HubRuntimes"][1])?,
        ],
        escrow: bytes(&data["EscrowRuntime"])?,
    };
    let mut rules = Vec::new();
    for (i, hash) in [
        b256!("f57a1b4c1740f4689565d93d6cdfdd7d7b03489bb6f41c4be96b9ec6ddbab1a0"),
        b256!("f657893a43de3e5fea8fb765680cbc916b05d6ba5e13f6c8b28e64ae0e5a23fa"),
    ]
    .into_iter()
    .enumerate()
    {
        assert_eq!(keccak256(&code.hub[i]), hash);
        let mut next = ProtocolVersion::V1.rules()?.clone();
        next.protocol_version = ProtocolVersion(2 + i as u32);
        next.hub_hash = hash;
        rules.push(next);
    }
    rules[1].deposit_escrow_hash =
        b256!("694a9437003cd84b9cdae1750edcd3104bc9f558acbd8751833129a355a76b12");
    assert_eq!(keccak256(&code.escrow), rules[1].deposit_escrow_hash);
    let release = history(data, rules)?;
    assert_eq!(release.steps.len(), 5);
    Ok((release, code))
}

fn history(data: Value, rules: Vec<ProtocolRules>) -> Result<Release> {
    let genesis: Value = serde_json::from_str(include_str!("../../spec/genesis/manifest.json"))?;
    let steps = data["Steps"].as_array().unwrap().clone();
    let parent = ReplayRecord::decode_canonical(&bytes(&steps[0]["Record"])?)?
        .replay
        .body
        .context
        .parent;
    let approved: Value =
        serde_json::from_str(include_str!("../../spec/genesis/commitments.json"))?;
    for (name, root) in [
        ("GenesisBlockID", parent.block_id),
        ("ConsensusStateRoot", parent.consensus_root),
        ("ExecutionBlockHash", parent.execution_hash),
        ("ExecutionStateRoot", parent.execution_root),
    ] {
        assert_eq!(
            B256::from(root),
            serde_json::from_value::<B256>(approved[name].clone())?
        );
    }
    let schedule = Schedule::new(
        ProtocolVersion::V1,
        parent.time,
        serde_json::from_value(data["Upgrades"].clone())?,
    )?;
    let beneficiary = |v: &Value| {
        serde_json::from_value::<Address>(v["Beneficiary"].clone()).map(Address::into_array)
    };
    Ok(Release {
        instance: serde_json::from_value(genesis["Instance"].clone())?,
        schedule,
        rules,
        steps,
        rewards: RolePayments {
            coinbase: beneficiary(&genesis["Sequencers"][0])?,
            fixed_gwei: genesis["Economics"]["FixedRewardGwei"].as_u64().unwrap(),
            validator: beneficiary(&genesis["Validator"])?,
            bid_gwei: 1,
        },
    })
}
