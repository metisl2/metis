use alloy_primitives::{B256, hex};
use anyhow::Result;
use metis_protocol::l1::history::{HistoryFact, HistoryFacts};
use metis_protocol::proof_artifact::{
    Dependency, ProgramRoute, STATE, StateBatch, StateShard, StateStatement, TaskInputs,
    schedule_commitment,
};
use metis_protocol::{ProtocolUpgrade, ProtocolVersion, Schedule};
use serde_json::Value;
use ssz::{Decode, Encode};

#[test]
fn state_shard_connections() -> Result<()> {
    let v: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/state-shards.json"
    ))?;
    let hash = |key: &str| serde_json::from_value::<B256>(v[key].clone());
    let manifest = hex::decode(v["manifest"].as_str().unwrap())?;
    assert_eq!(manifest.len(), 256);
    let mut batch = StateBatch {
        network: hash("network")?,
        settlement: hash("settlement")?,
        protocol_version: serde_json::from_value(v["protocolVersion"].clone())?,
        start_height: v["startHeight"].as_u64().unwrap(),
        end_height: v["endHeight"].as_u64().unwrap(),
        parent_block_id: hash("parentBlockID")?,
        last_block_id: hash("lastBlockID")?,
        parent_anchor: hash("parentAnchor")?,
        post_anchor: hash("postAnchor")?,
        batch_id: hash("batchID")?,
        schedule_commitment: hash("schedule")?,
        ethereum_genesis: hash("ethereumGenesis")?,
        authentication: hash("authentication")?,
        start_execution_time: u64::from_be_bytes(manifest[112..120].try_into()?),
        end_execution_time: u64::from_be_bytes(manifest[120..128].try_into()?),
        auth_list_commitment: hash("authListCommitment")?,
        replay_commitment: hash("replayCommitment")?,
    };
    let mut approved = vec![];
    let mut shards = vec![];
    for child in v["children"].as_array().unwrap() {
        let field = |key: &str| {
            serde_json::from_value::<B256>(child[key].clone())
                .unwrap()
                .0
        };
        let route = ProgramRoute {
            program_id: field("program"),
            verifying_key_id: field("vk"),
            format_id: field("format"),
        };
        let bytes = |key: &str| hex::decode(child[key].as_str().unwrap()).unwrap();
        let inputs = TaskInputs::from_ssz_bytes(&bytes("inputs")).unwrap();
        let statement = StateStatement::from_ssz_bytes(&bytes("statement")).unwrap();
        assert_eq!(inputs.as_ssz_bytes(), bytes("inputs"));
        assert_eq!(statement.as_ssz_bytes(), bytes("statement"));
        assert_eq!(statement.as_ssz_bytes().len(), 288);
        assert_eq!(inputs.statement, statement.commitment()?.0);
        assert_eq!(inputs.task_id(STATE, &route)?.0, field("taskID"));
        approved.push(Dependency {
            task: field("taskID"),
            route,
        });
        let mut facts = HistoryFacts::default();
        facts.extend(serde_json::from_value::<Vec<HistoryFact>>(
            child["facts"].clone(),
        )?)?;
        shards.push(StateShard {
            facts,
            route,
            inputs,
            statement,
        });
    }
    assert_eq!(shards.len(), 2);
    let upgrades = [
        ProtocolUpgrade {
            timestamp: batch.end_execution_time + 1,
            version: ProtocolVersion(2),
        },
        ProtocolUpgrade {
            timestamp: batch.end_execution_time + 2,
            version: ProtocolVersion(3),
        },
    ];
    for n in 0..=2 {
        let schedule = Schedule::new(ProtocolVersion::V1, 0, upgrades[..n].to_vec())?;
        assert_eq!(
            schedule_commitment(&schedule, batch.protocol_version)?,
            hash("schedule")?
        );
        batch.verify_shards(&schedule, &approved, &shards)?;
    }
    let crossed = Schedule::new(
        ProtocolVersion::V1,
        0,
        vec![ProtocolUpgrade {
            timestamp: batch.end_execution_time,
            version: ProtocolVersion(2),
        }],
    )?;
    assert!(batch.verify_shards(&crossed, &approved, &shards).is_err());
    let schedule = Schedule::new(ProtocolVersion::V1, 0, upgrades.to_vec())?;
    let start = std::mem::take(&mut batch.start_execution_time);
    assert!(
        batch.verify_shards(&schedule, &approved, &shards).is_err(),
        "zero execution time"
    );
    batch.start_execution_time = start;
    batch.schedule_commitment[0] ^= 1;
    assert!(batch.verify_shards(&schedule, &approved, &shards).is_err());
    batch.schedule_commitment[0] ^= 1;
    batch.authentication[0] ^= 1;
    assert!(batch.verify_shards(&schedule, &approved, &shards).is_err());
    batch.authentication[0] ^= 1;
    let original = std::mem::take(&mut shards[0].facts);
    assert!(batch.verify_shards(&schedule, &approved, &shards).is_err());
    shards[0].facts = original;
    // Use each independently recomputed approval. Reject on the actual
    // initial, intermediate or terminal fold even when the TaskID matches.
    for case in v["disconnected"].as_array().unwrap() {
        let i = usize::try_from(case["index"].as_u64().unwrap())?;
        let bytes = hex::decode(case["statement"].as_str().unwrap())?;
        let output = StateStatement::from_ssz_bytes(&bytes).unwrap();
        let original = std::mem::replace(&mut shards[i].statement, output);
        shards[i].inputs.statement = shards[i].statement.commitment()?.0;
        let task = serde_json::from_value::<B256>(case["taskID"].clone())?;
        assert_ne!(task.0, approved[i].task);
        assert_eq!(shards[i].inputs.task_id(STATE, &shards[i].route)?, task);
        let prior = std::mem::replace(&mut approved[i].task, task.0);
        assert!(
            batch.verify_shards(&schedule, &approved, &shards).is_err(),
            "{}",
            case["name"]
        );
        approved[i].task = prior;
        shards[i].inputs.statement = original.commitment()?.0;
        shards[i].statement = original;
    }
    assert!(
        batch
            .verify_shards(&schedule, &approved[..1], &shards[..1])
            .is_err()
    );
    shards.swap(0, 1);
    assert!(batch.verify_shards(&schedule, &approved, &shards).is_err());
    shards.swap(0, 1);
    shards[1].route.verifying_key_id[0] ^= 1;
    assert!(batch.verify_shards(&schedule, &approved, &shards).is_err());
    shards[1].route = approved[1].route;
    // A stale route approval fails even when its TaskID is unchanged.
    approved[1].route.format_id[0] ^= 1;
    assert!(batch.verify_shards(&schedule, &approved, &shards).is_err());
    approved[1].route = shards[1].route;
    let original_inputs = shards[1].inputs.as_ssz_bytes();
    let original_statement = shards[1].statement.as_ssz_bytes();
    for offset in (0..original_statement.len()).step_by(32) {
        let mut bytes = original_statement.clone();
        bytes[offset] ^= 1;
        shards[1].statement = StateStatement::from_ssz_bytes(&bytes).unwrap();
        assert_ne!(
            shards[1].statement.commitment()?.0,
            shards[1].inputs.statement
        );
        assert!(batch.verify_shards(&schedule, &approved, &shards).is_err());
        bytes[offset..offset + 32].fill(0);
        assert!(
            StateStatement::from_ssz_bytes(&bytes)
                .unwrap()
                .commitment()
                .is_err()
        );
    }
    // Recommit each changed child, including its approval. Matching a TaskID
    // alone must not allow a gap, overlap or an unrelated Batch or anchor.
    for case in [
        "gap",
        "overlap",
        "parent",
        "anchor",
        "schedule",
        "authentication",
        "network",
        "settlement",
        "batch",
        "tail",
        "post",
    ] {
        let s = &mut shards[1];
        s.inputs = TaskInputs::from_ssz_bytes(&original_inputs).unwrap();
        s.statement = StateStatement::from_ssz_bytes(&original_statement).unwrap();
        match case {
            "gap" => s.inputs.start_height += 1,
            "overlap" => s.inputs.start_height -= 1,
            "parent" => s.inputs.parent_block_id[0] ^= 1,
            "anchor" => s.inputs.parent_anchor[0] ^= 1,
            "schedule" => s.statement.schedule[0] ^= 1,
            "authentication" => s.statement.authentication[0] ^= 1,
            "network" => s.inputs.network[0] ^= 1,
            "settlement" => s.inputs.settlement[0] ^= 1,
            "batch" => s.inputs.batch_ref[0] ^= 1,
            "tail" => s.inputs.last_block_id[0] ^= 1,
            "post" => s.statement.post_anchor[0] ^= 1,
            _ => unreachable!(),
        }
        s.inputs.statement = s.statement.commitment()?.0;
        approved[1].task = s.inputs.task_id(STATE, &s.route)?.0;
        assert!(
            batch.verify_shards(&schedule, &approved, &shards).is_err(),
            "{case}"
        );
    }
    Ok(())
}
