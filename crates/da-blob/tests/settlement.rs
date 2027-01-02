#[path = "../../test-support/published.rs"]
mod published;
use alloy_primitives::B256;
use anyhow::Result;
use metis_da_blob::{
    manifest::BatchManifest,
    settlement::{HistoryCheckpoint, ProofConfig, RangeCommitments, SettlementPublicValues},
};
use metis_protocol::proof_artifact::schedule_commitment;
use metis_protocol::{DACodecVersion, HistoryVersion, ProtocolUpgrade, ProtocolVersion, Schedule};
use published::opening;
use serde_json::Value;

#[test]
fn settlement_commitments() -> Result<()> {
    let vector: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/settlement-config.json"
    ))?;
    let mut config: ProofConfig = serde_json::from_value(vector.clone())?;
    let timestamps: Vec<u64> = serde_json::from_value(vector["upgradeTimestamps"].clone())?;
    let versions: Vec<ProtocolVersion> = serde_json::from_value(vector["upgradeVersions"].clone())?;
    assert_eq!(timestamps.len(), versions.len());
    let initial: ProtocolVersion =
        serde_json::from_value(vector["initialProtocolVersion"].clone())?;
    let upgrades: Vec<_> = timestamps
        .into_iter()
        .zip(versions)
        .map(|(timestamp, version)| ProtocolUpgrade { timestamp, version })
        .collect();
    let hash = |v: &Value| serde_json::from_value::<B256>(v.clone());
    assert_eq!(
        config.settlement_program.commitment()?,
        hash(&vector["settlementProgramCommitment"])?
    );
    let prefixes = vector["prefixes"].as_array().unwrap();
    assert_eq!(prefixes.len(), 3);
    for n in 0..=upgrades.len() {
        let schedule = Schedule::new(initial, 0, upgrades[..n].to_vec())?;
        for (i, expected) in prefixes.iter().enumerate() {
            let version = serde_json::from_value(expected["protocolVersion"].clone())?;
            let prefix = schedule_commitment(&schedule, version);
            if i > n {
                assert!(prefix.is_err());
                continue;
            }
            assert_eq!(prefix?, hash(&expected["scheduleCommitment"])?);
            assert_eq!(
                config.hash(version, DACodecVersion::V1)?,
                hash(&expected["proofConfigHash"])?
            );
        }
    }
    let candidate = &vector["candidate"];
    let version = serde_json::from_value(candidate["protocolVersion"].clone())?;
    let schedule = Schedule::new(
        initial,
        0,
        vec![ProtocolUpgrade {
            timestamp: candidate["timestamp"].as_u64().unwrap(),
            version,
        }],
    )?;
    let prefix = schedule_commitment(&schedule, version)?;
    let config_hash = config.hash(version, DACodecVersion::V1)?;
    assert_eq!(prefix, hash(&candidate["scheduleCommitment"])?);
    assert_ne!(prefix, hash(&prefixes[1]["scheduleCommitment"])?);
    assert_eq!(config_hash, hash(&candidate["proofConfigHash"])?);
    assert_eq!(config_hash, hash(&prefixes[1]["proofConfigHash"])?);
    assert!(config.hash(ProtocolVersion(0), DACodecVersion::V1).is_err());
    for unknown in [0, 2] {
        assert!(config.hash(version, DACodecVersion(unknown)).is_err());
    }
    config.history_version = HistoryVersion(0);
    assert!(config.hash(version, DACodecVersion::V1).is_err());
    config.history_version =
        serde_json::from_value(vector["historyUpgrade"]["historyVersion"].clone())?;
    let h2 = vector["historyUpgrade"]["prefixes"].as_array().unwrap();
    assert_eq!(h2.len(), prefixes.len());
    for (old, new) in prefixes.iter().zip(h2) {
        let protocol = serde_json::from_value(old["protocolVersion"].clone())?;
        assert_eq!(new["protocolVersion"], old["protocolVersion"]);
        assert_eq!(new["scheduleCommitment"], old["scheduleCommitment"]);
        assert_eq!(
            config.hash(protocol, DACodecVersion::V1)?,
            hash(&new["proofConfigHash"])?
        );
        assert_ne!(new["proofConfigHash"], old["proofConfigHash"]);
    }
    config.history_version = HistoryVersion::V1;
    assert_eq!(config.hash(version, DACodecVersion::V1)?, config_hash);
    config.settlement_program.verificationKeyCommitment[0] ^= 1;
    assert_ne!(config.hash(version, DACodecVersion::V1)?, config_hash);
    config.settlement_program.verificationKeyCommitment = B256::ZERO;
    assert!(config.hash(version, DACodecVersion::V1).is_err());
    Ok(())
}

fn registration_vector() -> Result<(HistoryCheckpoint, B256)> {
    let mut v: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/history-checkpoint.json"
    ))?;
    let id = v.as_object_mut().unwrap().remove("CheckpointID").unwrap();
    Ok((serde_json::from_value(v)?, serde_json::from_value(id)?))
}

#[test]
fn history_checkpoint() -> Result<()> {
    let (mut checkpoint, expected) = registration_vector()?;
    assert_eq!(checkpoint.id()?, expected);
    checkpoint.instance[0] ^= 1;
    assert_ne!(checkpoint.id()?, expected);
    checkpoint.instance[0] ^= 1;
    checkpoint.history_version = HistoryVersion(2);
    assert_ne!(checkpoint.id()?, expected);
    checkpoint.history_version = HistoryVersion(0);
    assert!(checkpoint.id().is_err());
    Ok(())
}

fn bind_range(public: &mut SettlementPublicValues, manifests: &[BatchManifest]) -> Result<()> {
    let expected = RangeCommitments::from_manifests(manifests)?;
    public.batchCommitment = expected.batch_commitment;
    public.replayCommitment = expected.replay_commitment;
    public.rangePublicationCommitment = expected.range_publication_commitment;
    Ok(())
}

#[test]
fn frozen_version_inputs() -> Result<()> {
    use alloy_primitives::hex;
    // Reuse the canonical two-height shape. These synthetic V2 timestamps
    // exercise proof admission, without enabling a new production STF.
    let vector: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/settlement-config.json"
    ))?;
    let range: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/current-range.json"
    ))?;
    let bytes = |field: &str| hex::decode(range[field].as_str().unwrap());
    let mut m = BatchManifest::decode(&bytes("manifest")?)?;
    let mut journal = SettlementPublicValues::decode(&bytes("publicValues")?)?;
    let cfg: ProofConfig = serde_json::from_value(vector.clone())?;
    let v1 = ProtocolVersion::V1;
    let v2 = ProtocolVersion(2);
    let plan = |time, append| {
        let mut upgrades = vec![ProtocolUpgrade {
            timestamp: time,
            version: v2,
        }];
        if append {
            upgrades.push(ProtocolUpgrade {
                timestamp: 1100,
                version: ProtocolVersion(3),
            });
        }
        Schedule::new(v1, 990, upgrades)
    };
    let approved = plan(1000, false)?;
    let extended = plan(1000, true)?;
    let candidate = plan(1001, false)?;
    let network = serde_json::from_value(vector["network"].clone())?;
    m.network_instance_id = network;
    m.start_execution_time = 1002;
    m.end_execution_time = 1099;
    journal.network = network;
    journal.proofConfigHash =
        serde_json::from_value(vector["prefixes"][1]["proofConfigHash"].clone())?;
    journal.scheduleCommitment =
        serde_json::from_value(vector["prefixes"][1]["scheduleCommitment"].clone())?;
    bind_range(&mut journal, std::slice::from_ref(&m))?;
    let p = cfg.hash(v2, m.da_codec_version)?;
    let frozen = journal
        .statement(p, &approved, std::slice::from_ref(&m))?
        .commitment()?;
    let accepted = journal.accepted_id();
    let proof_schedule = journal.witness_schedule(v2, &approved)?;
    assert_eq!(proof_schedule.plan().version_at(999), v1);
    assert_eq!(proof_schedule.plan().version_at(1000), v2);
    assert!(proof_schedule.open_rules(999).is_err());
    // Host admission uses the latest complete plan. Witnesses contain just
    // the prefix, so the same exact historical inputs survive an extension.
    assert_eq!(
        journal
            .statement(p, &extended, std::slice::from_ref(&m))?
            .commitment()?,
        frozen
    );
    assert_eq!(
        journal.record().accepted_id(network, journal.instance),
        accepted
    );
    assert!(journal.witness_schedule(v2, &extended).is_err());
    assert!(journal.witness_schedule(v1, &approved).is_err());
    assert!(journal.witness_schedule(v2, &candidate).is_err());
    // Both activation tables select the same release for every Open in
    // this interval. A self-consistent replacement must fail Host admission.
    let mut replacement = journal.clone();
    replacement.scheduleCommitment =
        metis_protocol::proof_artifact::schedule_commitment(&candidate, v2)?;
    assert_ne!(replacement.scheduleCommitment, journal.scheduleCommitment);
    assert_eq!(candidate.version_at(1002), v2);
    assert_eq!(candidate.version_at(1099), v2);
    replacement.witness_schedule(v2, &candidate)?;
    replacement.statement(p, &candidate, std::slice::from_ref(&m))?;
    assert!(
        replacement
            .statement(p, &approved, std::slice::from_ref(&m))
            .is_err()
    );
    assert!(
        journal
            .statement(p, &candidate, std::slice::from_ref(&m))
            .is_err()
    );
    assert!(
        journal
            .statement(
                cfg.hash(v1, m.da_codec_version)?,
                &extended,
                std::slice::from_ref(&m)
            )
            .is_err()
    );
    m.end_execution_time = 1100;
    bind_range(&mut journal, std::slice::from_ref(&m))?;
    assert!(
        journal
            .statement(p, &extended, std::slice::from_ref(&m))
            .is_err()
    );
    Ok(())
}

#[test]
fn proof_programs_are_selected_by_hash_and_registered_version() -> Result<()> {
    use alloy_primitives::{Address, hex, keccak256};
    use metis_da_blob::settlement::{
        ApprovedProgram, HistoryRoute, HistoryWitness, SettlementApproval, SettlementRoute,
    };
    use std::collections::BTreeMap;
    let vector: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/settlement-config.json"
    ))?;
    let config: ProofConfig = serde_json::from_value(vector.clone())?;
    let range: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/current-range.json"
    ))?;
    let bytes = |field: &str| hex::decode(range[field].as_str().unwrap());
    let manifests = [BatchManifest::decode(&bytes("manifest")?)?];
    let mut public = SettlementPublicValues::decode(&bytes("publicValues")?)?;
    let (registration, id) = registration_vector()?;
    let v1 = ProtocolVersion::V1;
    let h1 = HistoryVersion::V1;
    let h2 = HistoryVersion(2);
    let schedule = Schedule::new(v1, 0, vec![])?;
    let route = SettlementRoute {
        address: Address::repeat_byte(0x12),
        network: public.network,
        instance: public.instance,
        registry: serde_json::from_value(vector["history"].clone())?,
        registry_code_hash: B256::repeat_byte(0x22),
        history: HistoryRoute {
            genesis_hash: registration.network,
            history_instance: registration.instance,
        },
    };
    let witness = HistoryWitness {
        registry: route.registry,
        registration,
    };
    let entry = |version, cfg: ProofConfig| ApprovedProgram {
        aggregation: metis_protocol::proof_artifact::ProgramRoute {
            program_id: cfg.settlement_program.aggregationProgramID.0,
            verifying_key_id: cfg.settlement_program.verificationKeyCommitment.0,
            format_id: cfg.settlement_program.backendJournalSchema.0,
        },
        children: BTreeMap::new(),
        verifier: Address::repeat_byte(0x55),
        protocol_version: version,
        config: cfg,
        enabled: true,
    };
    let codec = manifests[0].da_codec_version;
    let p1 = config.hash(v1, codec)?;
    public.proofConfigHash = p1;
    public.historyCheckpointID = id;
    let facts = keccak256(b"test authenticated Ethereum facts");
    let history = route
        .verify_checkpoint(&public, &witness.registration, h1)?
        .statement(facts);
    let check = |programs: &BTreeMap<_, _>,
                 journal: &SettlementPublicValues,
                 version,
                 opening: &HistoryWitness,
                 required,
                 child: &_| {
        SettlementApproval {
            route: &route,
            schedule: &schedule,
            programs,
        }
        .statement(journal, &manifests, version, opening, required, child)?
        .commitment()
    };
    let mut programs = BTreeMap::from([(p1, entry(v1, config.clone()))]);
    let frozen = check(&programs, &public, h1, &witness, facts, &history)?;
    let historical_id = public.accepted_id();
    let mut alternate = config.clone();
    alternate.settlement_program.verificationKeyCommitment[0] ^= 1;
    let replacement = alternate.hash(v1, codec)?;
    let mut upgraded = public.clone();
    upgraded.proofConfigHash = replacement;
    assert!(check(&programs, &upgraded, h1, &witness, facts, &history).is_err());
    programs.insert(replacement, entry(v1, alternate));
    assert_ne!(
        check(&programs, &upgraded, h1, &witness, facts, &history)?,
        frozen
    );
    assert_ne!(upgraded.accepted_id(), historical_id);
    assert_eq!(
        check(&programs, &public, h1, &witness, facts, &history)?,
        frozen
    );

    let next = ProofConfig {
        history_version: h2,
        ..config
    };
    let mut witness2 = witness.clone();
    witness2.registration.history_version = h2;
    let mut p2 = public.clone();
    p2.historyCheckpointID = witness2.registration.id()?;
    p2.proofConfigHash = next.hash(v1, codec)?;
    let child2 = route
        .verify_checkpoint(&p2, &witness2.registration, h2)?
        .statement(facts);
    assert_ne!(history.commitment()?, child2.commitment()?);
    programs.insert(
        next.hash(ProtocolVersion(2), codec)?,
        entry(ProtocolVersion(2), next.clone()),
    );
    assert!(check(&programs, &p2, h2, &witness2, facts, &child2).is_err());
    programs.insert(p2.proofConfigHash, entry(v1, next));
    check(&programs, &p2, h2, &witness2, facts, &child2)?;
    assert_eq!(
        check(&programs, &public, h1, &witness, facts, &history)?,
        frozen
    );
    for (version, child, required) in [
        (h1, &child2, facts),
        (h2, &history, facts),
        (h2, &child2, keccak256(b"different facts")),
    ] {
        assert!(check(&programs, &p2, version, &witness2, required, child).is_err());
    }
    for field in ["network", "instance", "checkpoint", "proof"] {
        let mut bad = p2.clone();
        match field {
            "network" => bad.network[0] ^= 1,
            "instance" => bad.instance[0] ^= 1,
            "checkpoint" => bad.historyCheckpointID = id,
            _ => bad.proofConfigHash = public.proofConfigHash,
        }
        assert!(
            check(&programs, &bad, h2, &witness2, facts, &child2).is_err(),
            "{field}"
        );
    }
    let mut wrong = witness.clone();
    wrong.registry = route.address;
    assert!(check(&programs, &public, h1, &wrong, facts, &history).is_err());
    programs.get_mut(&p1).unwrap().enabled = false;
    assert!(check(&programs, &public, h1, &witness, facts, &history).is_err());
    check(&programs, &upgraded, h1, &witness, facts, &history)?;
    assert_eq!(
        public.record().accepted_id(route.network, route.instance),
        historical_id
    );
    let mut wrong = route.clone();
    wrong.history.history_instance[0] ^= 1;
    assert!(
        wrong
            .verify_checkpoint(&public, &witness.registration, h1)
            .is_err()
    );
    let mut other = route;
    other.history.genesis_hash[0] ^= 1;
    assert!(
        other
            .verify_checkpoint(&public, &witness.registration, h1)
            .is_err()
    );
    Ok(())
}

#[test]
fn ordered_range_commitments() -> Result<()> {
    use alloy_primitives::U256;
    use metis_da_blob::settlement::{
        batch_commitment, range_publication_commitment, replay_commitment,
    };
    let v: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/settlement-ranges.json"
    ))?;
    let vectors = v["vectors"].as_array().unwrap();
    assert_eq!(vectors.len(), 3);
    for (expected, n) in vectors.iter().zip([1, 2, 64]) {
        let hash = |key: &str| serde_json::from_value::<B256>(expected[key].clone());
        let batches: Vec<B256> = serde_json::from_value(expected["batches"].clone())?;
        let replays: Vec<B256> = serde_json::from_value(expected["replays"].clone())?;
        let bitmaps: Vec<U256> = serde_json::from_value(expected["bitmaps"].clone())?;
        assert_eq!(batches.len(), n);
        assert_eq!(batch_commitment(&batches)?, hash("batchCommitment")?);
        assert_eq!(replay_commitment(&replays)?, hash("replayCommitment")?);
        assert_eq!(
            range_publication_commitment(hash("range")?, &bitmaps),
            hash("rangePublicationCommitment")?
        );
    }
    assert!(batch_commitment(&[]).is_err());
    assert!(batch_commitment(&[B256::ZERO]).is_err());
    assert!(batch_commitment(&[B256::repeat_byte(1); 2]).is_err());
    assert!(batch_commitment(&(1..=65).map(B256::repeat_byte).collect::<Vec<_>>()).is_err());
    Ok(())
}

#[test]
fn expanded_batch_span_is_independent_of_download_limits() -> Result<()> {
    use metis_da_blob::manifest::{MAX_BATCH_BYTES, visit_proven_stream};
    use metis_protocol::normal::ReplayInputs;
    use ssz::Encode;
    let range: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/current-range.json"
    ))?;
    let bytes = |field: &str| alloy_primitives::hex::decode(range[field].as_str().unwrap());
    let mut m = BatchManifest::decode(&bytes("manifest")?)?;
    // Keep the NO_REVEAL sample distinct from the minimum validator envelope.
    let published = opening(
        SettlementPublicValues::decode(&bytes("publicValues")?)?
            .parent
            .consensusStateRoot,
    )
    .parent_published_anchor_root;
    let mut shortest = None;
    visit_proven_stream(&bytes("stream")?, published, MAX_BATCH_BYTES, |r, _| {
        if r.header.kind == 2 {
            shortest = Some(r.ssz_bytes_len());
        }
        Ok(())
    })?;
    assert_eq!(shortest.expect("missing NO_REVEAL sample"), 812);
    let minimum = 185 + 8 + 292 + 4 + 8 + 1 + 32;
    assert_eq!(minimum, ReplayInputs::minimum_ssz_bytes());
    let limit = (MAX_BATCH_BYTES - 8) / (4 + minimum);
    assert_eq!(limit, 62_345);
    // Exercise metadata admission only. The record and Blob checks still
    // require actual signed history and matching authenticated carriers.
    m.encoded_length = MAX_BATCH_BYTES as u64;
    m.end_height = limit as u64;
    let bound = RangeCommitments::from_manifests(std::slice::from_ref(&m))?;
    assert_eq!(bound.blob_count, 256);
    // A nonzero on-chain word for positions 0..254 is still incomplete.
    use alloy_primitives::U256;
    use metis_da_blob::settlement::range_publication_commitment;
    let mut journal = SettlementPublicValues::decode(&bytes("publicValues")?)?;
    journal.post.consensusHeight = m.end_height;
    bind_range(&mut journal, std::slice::from_ref(&m))?;
    journal.claim(std::slice::from_ref(&m))?;
    assert_eq!(
        journal.rangePublicationCommitment,
        range_publication_commitment(bound.range, &[U256::MAX])
    );
    let partial = (U256::ONE << 255) - U256::ONE;
    journal.rangePublicationCommitment = range_publication_commitment(bound.range, &[partial]);
    assert!(journal.claim(std::slice::from_ref(&m)).is_err());
    m.encoded_length += 1;
    assert!(RangeCommitments::from_manifests(std::slice::from_ref(&m)).is_err());
    m.encoded_length -= 1;
    m.end_height += 1;
    assert!(RangeCommitments::from_manifests(&[m]).is_err());
    Ok(())
}
