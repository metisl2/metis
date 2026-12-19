use super::*;
use crate::l1::{MINIMAL, authenticate};
use serde_json::json;
use std::{fs, path::Path};

// Distinct approved networks for the captured openings. Neither the
// registration nor its opening supplies the Beacon layout.
const FULU_NETWORK: B256 =
    b256!("b82fb01d1d88019c7b2c93996cc525080bb887be3616924ed01916eda0396e1e");
const TEST_PROGRAM: &[HistoryRules] = &[
    HistoryRules {
        genesis_hash: FULU_NETWORK,
        version: HistoryVersion::V1,
        preset: &MAINNET,
        gloas_epoch: 6,
    },
    HistoryRules {
        genesis_hash: b256!("08fc9373799eeb6abbee9353990bbb1c11cace1674b7aec0f17616aa5c1c5842"),
        version: HistoryVersion::V1,
        preset: &MAINNET,
        gloas_epoch: 6,
    },
    HistoryRules {
        genesis_hash: b256!("5874cecba0b6e4d0b4511320c50bb9fb8a06b37c975cd7d51172d50083f45d9a"),
        version: HistoryVersion::V1,
        preset: &MINIMAL,
        gloas_epoch: 6,
    },
];

fn fixture(name: &str) -> Result<Value> {
    let dir =
        Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors/checkpoint-history");
    Ok(serde_json::from_slice(&fs::read(
        dir.join(format!("{name}.json")),
    )?)?)
}

fn check_opening(name: &str, opening: Value, registered: B256, fact: HistoryFact) -> Result<()> {
    let c: HistoryCheckpoint = serde_json::from_value(fixture(&format!("{name}-registration"))?)?;
    let route = HistoryRoute {
        genesis_hash: c.network,
        history_instance: c.instance,
    };
    let registration = c.verify(&route, registered, HistoryVersion::V1)?;
    assert!(registration.for_program().is_err());
    let verified = registration.select(TEST_PROGRAM)?;
    let network = B256::repeat_byte(1);
    let mut facts = HistoryFacts::default();
    facts.insert(fact)?;
    c.check_coverage(&facts)?;
    let mut early = c.clone();
    early.slot = fact.slot - 1;
    assert!(early.check_coverage(&facts).is_err());
    early.slot = fact.slot;
    assert!(early.check_coverage(&facts).is_err());
    early.block_root = fact.beacon_root;
    early.check_coverage(&facts)?;
    let historical = HistoryOpening::Historical(&opening);
    assert_eq!(
        verified.verify_facts(network, &facts, &[historical])?,
        registration.statement(facts.commitment(network, route.genesis_hash)?)
    );
    assert!(verified.verify_facts(network, &facts, &[]).is_err());
    assert!(
        verified
            .verify_facts(network, &facts, &[historical, historical])
            .is_err()
    );
    let mut bad = c.clone();
    bad.state_root[0] ^= 1;
    assert!(bad.verify(&route, registered, HistoryVersion::V1).is_err());
    for field in ["StateBranch", "ExecutionBranch"] {
        let mut bad = opening.clone();
        bad[field][0] = json!(B256::ZERO);
        assert!(
            verified.verify_opening(fact, &bad).is_err(),
            "{name} {field}"
        );
        let mut long = opening.clone();
        long[field].as_array_mut().unwrap().push(json!(B256::ZERO));
        assert!(verified.verify_opening(fact, &long).is_err());
    }
    let mut bad = opening.clone();
    bad["ExecutionRLP"] = "0xc0".into();
    assert!(verified.verify_opening(fact, &bad).is_err());
    for wrong in [
        HistoryFact {
            slot: fact.slot + 1,
            ..fact
        },
        HistoryFact {
            execution_hash: fact.beacon_root,
            ..fact
        },
        HistoryFact {
            beacon_root: fact.execution_hash,
            ..fact
        },
    ] {
        assert!(verified.verify_opening(wrong, &opening).is_err());
    }
    Ok(())
}

#[test]
fn registered_fulu_and_gloas_state() -> Result<()> {
    // Go's registered-history fixtures. Both target blocks precede Gloas,
    // even though the second checkpoint uses the new BeaconState layout.
    for (name, slot, registered, beacon_root) in [
        (
            "fulu",
            32,
            b256!("d6190ee1415d645652a87c931cc4aabf22d0c017abff4273314a96a2b0c0c6f0"),
            b256!("06838599ae84badb2c205cca2ad5f8294dee7529e93237b2707d96d6117830fd"),
        ),
        (
            "gloas",
            160,
            b256!("fe986fdf6ab640d8c5e014847f6abe8322c70e8a943d050a6346ecedf3953133"),
            b256!("3fe6b9a45ac0bebb064cc521cf9110d0c07d4bf209cb773c5c110651208cfd12"),
        ),
    ] {
        let header = fixture(&format!("{slot}.execution"))?;
        check_opening(
            name,
            fixture(&format!("{name}-recent"))?,
            registered,
            HistoryFact {
                slot,
                beacon_root,
                execution_hash: serde_json::from_value(header["hash"].clone())?,
            },
        )?;
    }
    Ok(())
}

#[test]
fn history_before_and_after_ring_eviction() -> Result<()> {
    for (prefix, beacon_root) in [
        (
            "window",
            b256!("71812da5655fbca3b7023a3640c083d2ee16c0dc10407a4f53391a630c13f2c0"),
        ),
        (
            "minimal/window",
            b256!("6a77667178bc31a7db857c197ca188265a501287020751bf210e8782c25aa22f"),
        ),
    ] {
        let expected = fixture(&format!("{prefix}/result"))?;
        let (_, hash) = expected["anchor"]
            .as_str()
            .unwrap()
            .split_once(' ')
            .unwrap();
        let fact = HistoryFact {
            slot: expected["target"].as_u64().unwrap(),
            beacon_root,
            execution_hash: hash.parse()?,
        };
        for kind in ["recent", "historical"] {
            let name = format!("{prefix}/{kind}");
            check_opening(
                &name,
                fixture(&format!("{name}-opening"))?,
                serde_json::from_value(expected[format!("{kind}ID")].clone())?,
                fact,
            )?;
        }
    }
    Ok(())
}

#[test]
fn gloas_checkpoint_uses_completed_parent_execution() -> Result<()> {
    let mut source: Value = serde_json::from_reader(flate2::read::GzDecoder::new(
        &include_bytes!("../../../../../spec/testvectors/gloas-inherit.json.gz")[..],
    ))?;
    source["light"] = source["child"].clone();
    let anchor = authenticate(&source["authority"], &source)?;
    let fact = HistoryFact::from(&anchor);
    let finalized = &source["child"]["data"]["finalized_header"];
    let block = &finalized["beacon"];
    let branch = &finalized["execution_branch"];
    // Synthetic registration of an independently authenticated finalized
    // block at the first Gloas slot. No state branch is required for itself.
    let route = HistoryRoute {
        genesis_hash: serde_json::from_value(source["authority"]["genesis"].clone())?,
        history_instance: B256::repeat_byte(1),
    };
    // Independently authenticate the development H1 parent, whose exact
    // block-hash branch is retained in a later light-client wire format.
    let authority: Value =
        serde_json::from_str(include_str!("../../../../../spec/genesis/authority.json"))?;
    let evidence: Value =
        serde_json::from_str(include_str!("../../../../../spec/genesis/evidence.json"))?;
    let initial = HistoryFact::from(&authenticate(&authority, &evidence)?);
    let parent = &source["upgraded"]["data"]["finalized_header"];
    let h1 = HistoryCheckpoint {
        network: serde_json::from_value(authority["genesis"].clone())?,
        instance: route.history_instance,
        epoch: 2,
        slot: initial.slot,
        block_root: initial.beacon_root,
        state_root: serde_json::from_value(parent["beacon"]["state_root"].clone())?,
        history_version: HistoryVersion::V1,
    };
    let original = h1
        .verify(&route, h1.id()?, HistoryVersion::V1)?
        .for_program()?;
    let normalized = parent["execution_branch"].as_array().unwrap();
    let exact = json!(&normalized[2..]);
    original.verify_checkpoint_block(initial, &parent["beacon"], &exact)?;
    assert!(
        original
            .verify_checkpoint_block(initial, &parent["beacon"], &parent["execution_branch"])
            .is_err()
    );
    // This test Genesis reuses the development EL genesis but activates
    // Gloas at epoch 5. Bind it to the separate H2 test program.
    let h2 = HistoryRules {
        version: HistoryVersion(2),
        gloas_epoch: 5,
        ..DEVELOPMENT_PROGRAM[0]
    };
    let c = HistoryCheckpoint {
        network: route.genesis_hash,
        instance: route.history_instance,
        epoch: 5,
        slot: fact.slot,
        state_root: serde_json::from_value(block["state_root"].clone())?,
        block_root: fact.beacon_root,
        history_version: h2.version,
    };
    assert_eq!(c.slot, h2.gloas_epoch * h2.preset.slots_per_epoch);
    let registered = c.verify(&route, c.id()?, h2.version)?;
    assert!(registered.for_program().is_err());
    let verified = registered.select(&[h2])?;
    let mut facts = HistoryFacts::default();
    facts.insert(fact)?;
    let opening = HistoryOpening::Checkpoint {
        block,
        execution_branch: branch,
    };
    let statement = verified.verify_facts(B256::repeat_byte(9), &facts, &[opening])?;
    assert_eq!(statement.history_version, HistoryVersion(2));
    assert_eq!(statement.checkpoint, c.id()?.0);
    let mut wrong_fact = fact;
    wrong_fact.execution_hash[0] ^= 1;
    assert!(
        verified
            .verify_checkpoint_block(wrong_fact, block, branch)
            .is_err()
    );
    let old = HistoryCheckpoint {
        history_version: HistoryVersion::V1,
        ..c
    };
    let h1 = old
        .verify(&route, old.id()?, HistoryVersion::V1)?
        .for_program()?;
    assert!(h1.verify_checkpoint_block(fact, block, branch).is_err());
    original.verify_checkpoint_block(initial, &parent["beacon"], &exact)?;
    Ok(())
}

#[test]
fn historical_program_remains_valid_after_independent_history_upgrade() -> Result<()> {
    let reg = fixture("gloas-registration")?;
    for (field, value) in [("GloasEpoch", 5), ("SlotsPerEpoch", 8)] {
        let mut supplied = reg.clone();
        supplied[field] = value.into();
        assert!(serde_json::from_value::<HistoryCheckpoint>(supplied).is_err());
    }
    let old: HistoryCheckpoint = serde_json::from_value(reg)?;
    let route = HistoryRoute {
        genesis_hash: FULU_NETWORK,
        history_instance: old.instance,
    };
    let new = HistoryCheckpoint {
        history_version: HistoryVersion(2),
        ..old.clone()
    };
    let id = b256!("fe986fdf6ab640d8c5e014847f6abe8322c70e8a943d050a6346ecedf3953133");
    let next = b256!("19966419fccd1aaf2acc7122ec04d55bbd239e9435940247223cbb4e6ebaaccf");
    let h1 = old.verify(&route, id, HistoryVersion::V1)?;
    let h2 = new.verify(&route, next, HistoryVersion(2))?;
    assert!(old.verify(&route, id, HistoryVersion(0)).is_err());
    assert!(old.verify(&route, id, HistoryVersion(2)).is_err());
    assert!(new.verify(&route, next, HistoryVersion::V1).is_err());
    assert!(new.verify(&route, id, HistoryVersion(2)).is_err());
    let approval = [HistoryRules {
        version: HistoryVersion(2),
        ..TEST_PROGRAM[0]
    }];
    assert!(h2.select(TEST_PROGRAM).is_err());
    assert!(h1.select(&approval).is_err());
    let fact = HistoryFact {
        slot: 160,
        beacon_root: b256!("3fe6b9a45ac0bebb064cc521cf9110d0c07d4bf209cb773c5c110651208cfd12"),
        execution_hash: serde_json::from_value(fixture("160.execution")?["hash"].clone())?,
    };
    let opening = fixture("gloas-recent")?;
    h1.select(TEST_PROGRAM)?.verify_opening(fact, &opening)?;
    h2.select(&approval)?.verify_opening(fact, &opening)?;
    h1.select(TEST_PROGRAM)?.verify_opening(fact, &opening)?;
    for invalid in [
        HistoryRules {
            preset: &MINIMAL,
            ..approval[0]
        },
        HistoryRules {
            gloas_epoch: 7,
            ..approval[0]
        },
    ] {
        assert!(
            h2.select(&[invalid])?
                .verify_opening(fact, &opening)
                .is_err()
        );
    }
    Ok(())
}

#[test]
fn shared_facts_are_ordered_and_deduplicated() -> Result<()> {
    let vector: Value = serde_json::from_str(include_str!(
        "../../../../../spec/testvectors/da/history-facts.json"
    ))?;
    let network = serde_json::from_value(vector["Network"].clone())?;
    let genesis = serde_json::from_value(vector["EthereumGenesis"].clone())?;
    let mut union = HistoryFacts::default();
    assert!(union.commitment(network, genesis).is_err());
    for batch in vector["Batches"].as_array().unwrap() {
        let mut used = HistoryFacts::default();
        used.extend(serde_json::from_value::<Vec<HistoryFact>>(
            batch["Facts"].clone(),
        )?)?;
        assert_eq!(
            used.commitment(network, genesis)?,
            serde_json::from_value::<B256>(batch["Authentication"].clone())?
        );
        union.extend(used.iter())?;
    }
    let expected = serde_json::from_value::<B256>(vector["Union"].clone())?;
    assert_eq!(union.commitment(network, genesis)?, expected);
    assert!(union.iter().map(|f| f.slot).eq([2, 255, 256]));
    let fact = union.iter().next().unwrap();
    for alternate in [
        HistoryFact {
            execution_hash: genesis,
            ..fact
        },
        HistoryFact {
            beacon_root: network,
            ..fact
        },
    ] {
        assert!(union.insert(alternate).is_err());
    }
    assert_eq!(union.commitment(network, genesis)?, expected);
    assert_ne!(union.commitment(genesis, network)?, expected);
    Ok(())
}
