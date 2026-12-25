use super::*;
use crate::l1::{MINIMAL, authenticate};
use serde_json::json;
use std::{fs, path::Path};

// Distinct approved networks for the captured openings. Neither the
// registration nor its opening supplies the Beacon layout.
const TEST_PROGRAM: &[HistoryRules] = &[
    HistoryRules {
        genesis_hash: b256!("f70cef4759323a1d161a191dd73ce935e864a17fba95f09cbe70b26a10da9e87"),
        version: HistoryVersion::V1,
        preset: &MAINNET,
    },
    HistoryRules {
        genesis_hash: b256!("8acc689393e5a43544ced7b098fc3e795a2d0b251c7eccba6bad4212ffc96b2d"),
        version: HistoryVersion::V1,
        preset: &MINIMAL,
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
    assert_eq!(
        registration.for_program().is_ok(),
        c.network == DEVELOPMENT_PROGRAM[0].genesis_hash
    );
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
fn history_before_and_after_ring_eviction() -> Result<()> {
    for (prefix, beacon_root, record, kinds) in [
        (
            "window",
            b256!("06e53eb0ef22f449ca48c2e9339d177061cd2b05fb85d912951f86813b21ef7e"),
            "baseline",
            &["recent"][..],
        ),
        (
            "minimal/window",
            b256!("d547a524e68c4f6586edf7d325315726a131b36e6a83cf788233fb60e50cfe9a"),
            "result",
            &["recent", "historical"][..],
        ),
    ] {
        let expected = fixture(&format!("{prefix}/{record}"))?;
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
        for kind in kinds {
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
    let mut source: Value = serde_json::from_slice(include_bytes!(
        "../../../../../spec/testvectors/gloas-inherit.json"
    ))?;
    source["light"] = source["child"].clone();
    let anchor = authenticate(
        &serde_json::from_value(source["authority"].clone())?,
        &source,
    )?;
    let fact = HistoryFact::from(&anchor);
    let finalized = &source["child"]["data"]["finalized_header"];
    let block = &finalized["beacon"];
    let branch = &finalized["execution_branch"];
    // Synthetic registration of an independently authenticated finalized
    // Gloas block after skipped slots. No state branch is required for itself.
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
    let initial = HistoryFact::from(&authenticate(
        &serde_json::from_value(authority.clone())?,
        &evidence,
    )?);
    let parent = &source["parent"]["data"]["finalized_header"];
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
    let exact = &parent["execution_branch"];
    original.verify_checkpoint_block(initial, &parent["beacon"], exact)?;
    let mut padded = exact.clone();
    padded.as_array_mut().unwrap().insert(0, json!(B256::ZERO));
    assert!(
        original
            .verify_checkpoint_block(initial, &parent["beacon"], &padded)
            .is_err()
    );
    // The same Gloas rules can be authorized by separate H1 and H2 programs.
    let h2 = HistoryRules {
        version: HistoryVersion(2),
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
    assert_eq!(c.slot, c.epoch * h2.preset.slots_per_epoch);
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
    h1.verify_checkpoint_block(fact, block, branch)?;
    original.verify_checkpoint_block(initial, &parent["beacon"], exact)?;
    Ok(())
}

#[test]
fn historical_program_remains_valid_after_independent_history_upgrade() -> Result<()> {
    let reg = fixture("window/recent-registration")?;
    for (field, value) in [("GloasEpoch", 5), ("SlotsPerEpoch", 8)] {
        let mut supplied = reg.clone();
        supplied[field] = value.into();
        assert!(serde_json::from_value::<HistoryCheckpoint>(supplied).is_err());
    }
    let old: HistoryCheckpoint = serde_json::from_value(reg)?;
    let route = HistoryRoute {
        genesis_hash: TEST_PROGRAM[0].genesis_hash,
        history_instance: old.instance,
    };
    let new = HistoryCheckpoint {
        history_version: HistoryVersion(2),
        ..old.clone()
    };
    let id = b256!("c5ba85a16f1e814b89ab25326667583057fd4d102bfbde5d42a3e5f1720f4a43");
    let next = b256!("b1210a2a35e4e111c24a85140a51052a6e9f1cd59cdc0798bd6704d8756bb5cc");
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
        slot: 64,
        beacon_root: b256!("06e53eb0ef22f449ca48c2e9339d177061cd2b05fb85d912951f86813b21ef7e"),
        execution_hash: serde_json::from_value(
            fixture("window/target.execution")?["hash"].clone(),
        )?,
    };
    let opening = fixture("window/recent-opening")?;
    h1.select(TEST_PROGRAM)?.verify_opening(fact, &opening)?;
    h2.select(&approval)?.verify_opening(fact, &opening)?;
    h1.select(TEST_PROGRAM)?.verify_opening(fact, &opening)?;
    let invalid = HistoryRules {
        preset: &MINIMAL,
        ..approval[0]
    };
    assert!(
        h2.select(&[invalid])?
            .verify_opening(fact, &opening)
            .is_err()
    );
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

#[test]
fn hoodi_history_parent() -> Result<()> {
    let sample: Value = serde_json::from_str(include_str!(
        "../../../../../spec/testvectors/hoodi-boundary.json"
    ))?;
    let route = HistoryRoute {
        genesis_hash: HOODI_GENESIS,
        history_instance: B256::repeat_byte(1),
    };
    for (v, valid) in [(&sample, true), (&sample["before"], false)] {
        let block = &v["light"]["data"]["finalized_header"]["beacon"];
        let registration = HistoryCheckpoint {
            network: route.genesis_hash,
            instance: route.history_instance,
            epoch: 143_617,
            slot: num(&block["slot"])?,
            block_root: beacon(block)?.into(),
            state_root: serde_json::from_value(block["state_root"].clone())?,
            history_version: HistoryVersion::V1,
        };
        let verifier = registration
            .verify(&route, registration.id()?, HistoryVersion::V1)?
            .for_program()?;
        let opening = &v["opening"];
        let fact = HistoryFact {
            slot: HOODI_GLOAS_SLOT + 1,
            beacon_root: beacon(&opening["Block"])?.into(),
            execution_hash: serde_json::from_value(v["header"]["hash"].clone())?,
        };
        let result = verifier.verify_opening(fact, opening);
        if valid {
            result?;
        } else {
            assert_eq!(
                result.unwrap_err().to_string(),
                "pre-upgrade Hoodi execution parent"
            );
        }
    }
    Ok(())
}

#[test]
#[ignore = "requires explicitly collected Hoodi evidence"]
fn hoodi_history() -> Result<()> {
    let dir = std::env::var("METIS_HOODI_EVIDENCE")?;
    let read = |file: &str| -> Result<Value> {
        Ok(serde_json::from_slice(&fs::read(
            Path::new(&dir).join(format!("{file}.json")),
        )?)?)
    };
    let authority = read("authority")?;
    let evidence = read("evidence")?;
    let tip = authenticate(&serde_json::from_value(authority.clone())?, &evidence)?;
    let request = read("request")?;
    ensure!(
        fixed::<32>(&authority["genesis"])? == HOODI_GENESIS.0
            && fixed::<32>(&request["checkpoint"])?
                == fixed::<32>(&authority["lightClient"]["Checkpoint"])?,
        "wrong Hoodi trust checkpoint"
    );
    let period_slots = MAINNET.slots_per_epoch * MAINNET.epochs_per_period;
    let start = num(&evidence["bootstrap"]["data"]["header"]["beacon"]["slot"])?;
    let signed = num(&evidence["light"]["data"]["signature_slot"])?;
    ensure!(
        signed / period_slots > start / period_slots,
        "expected a signed committee transition"
    );
    let reference = read("reference")?;
    ensure!(
        fixed::<32>(&reference["beaconRoot"])? == tip.finalized
            && reference["beaconSlot"] == tip.slot
            && fixed::<32>(&reference["executionHash"])? == tip.execution
            && reference["executionNumber"] == tip.number,
        "reference differs from authenticated Hoodi tip"
    );
    let route = HistoryRoute {
        genesis_hash: HOODI_GENESIS,
        history_instance: serde_json::from_value(request["historyInstance"].clone())?,
    };
    let records = read("registrations")?;
    let mut target = None;
    for name in ["recent", "historical"] {
        ensure!(
            fixed::<32>(&records[name]["transaction"])? == fixed::<32>(&request[name])?
                && request["recent"] != request["historical"],
            "wrong registration transaction"
        );
        let c: HistoryCheckpoint = serde_json::from_value(records[name]["registration"].clone())?;
        let id = serde_json::from_value(records[name]["id"].clone())?;
        let verifier = c.verify(&route, id, HistoryVersion::V1)?.for_program()?;
        let opening = read(&format!("{name}-opening"))?;
        let fact = HistoryFact {
            slot: serde_json::from_value(request["targetSlot"].clone())?,
            beacon_root: beacon(&opening["Block"])?.into(),
            execution_hash: serde_json::from_value(read("target.execution")?["hash"].clone())?,
        };
        ensure!(
            c.slot <= tip.slot
                && c.slot > fact.slot
                && (c.slot - fact.slot > MAINNET.historical_slots) == (name == "historical"),
            "wrong Hoodi window"
        );
        verifier.verify_opening(fact, &opening)?;
        ensure!(target.get_or_insert(fact) == &fact, "target differs");
    }
    Ok(())
}
