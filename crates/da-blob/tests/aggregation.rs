//! Wiring of independently verified child statements. The Manifests and
//! anchors are from the signed backlog history. The proof routes and State
//! outputs here model the boundary after proof verification.
mod common;
#[path = "common/compact.rs"]
mod compact;
#[path = "../../test-support/published.rs"]
mod published;
use alloy_primitives::{Address, B256, U256, hex, keccak256};
use alloy_sol_types::SolValue;
use anyhow::Result;
use metis_da_blob::{
    manifest::BatchManifest,
    settlement::{
        ApprovedProgram, HistoryCheckpoint, HistoryRoute, HistoryWitness, ProofConfig,
        RangeCommitments, SettlementApproval, SettlementPublicValues, SettlementRoute,
        aggregation::{SettlementBatch, SettlementProofs, SettlementTask},
        range_publication_commitment,
    },
};
use metis_protocol::{
    DACodecVersion, HistoryVersion, ProtocolUpgrade, ProtocolVersion, Schedule,
    SignatureProofVersion,
    l1::history::{HistoryFact, HistoryFacts},
    proof_artifact::{
        DATA_AVAILABILITY, Dependency, HISTORY, PUBLIC_SIGNATURE_RANGE, ProgramRoute,
        SETTLEMENT_AGGREGATION, STATE, StateStatement, TaskInputs, initial_replay_commitment,
    },
    signature_batch::{SignaturePublicValues, initial_auth_list_commitment},
};
use serde_json::Value;
use std::collections::BTreeMap;

fn bind_children(task: &mut SettlementTask, children: &[SettlementTask]) -> Result<()> {
    task.inputs.dependencies = children
        .iter()
        .map(|c| {
            Ok(Dependency {
                route: c.route,
                task: c.inputs.task_id(c.kind, &c.route)?.0,
            })
        })
        .collect::<Result<Vec<_>>>()?
        .try_into()
        .unwrap();
    Ok(())
}

#[test]
fn settlement_joins_distinct_children_and_one_history() -> Result<()> {
    for count in [1, 2, 64] {
        check_children(count, ProtocolVersion::V1)?;
    }
    Ok(())
}

#[test]
#[cfg(metis_test_versions)]
fn interchangeable_versions_do_not_authorize_a_different_prefix() -> Result<()> {
    check_children(2, ProtocolVersion(2))
}

// Use a genuine opening for another consensus state with the same Published
// leaf. Rebuild the whole DA statement, keeping the installed State output.
fn other_parent(
    m: &BatchManifest,
    root: B256,
    schedule: metis_protocol::ReplaySchedule<'_>,
) -> Result<BatchManifest> {
    use metis_da_blob::{
        blob_versioned_hash,
        manifest::{MAX_BATCH_BYTES, blob_hash_root},
    };
    use metis_protocol::{
        normal::ReplayRecord, proof_artifact::append_replay_height,
        signature_batch::append_auth_height,
    };
    use ssz::Encode;
    let history: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/requests/TestHubBacklogAcrossConsensusOnlyResults.json"
    ))?;
    let raw = hex::decode(history["Steps"][0]["Record"].as_str().unwrap())?;
    let source = ReplayRecord::decode_canonical(&raw)?;
    let mut row = metis_protocol::normal::ReplayFields {
        header: source.header.clone(),
        body: source.body.clone(),
    };
    let parent = &mut row.body.context.parent;
    assert_ne!(parent.consensus_root, root.0);
    let opening = published::opening(root);
    assert_eq!(
        opening.parent_published_anchor_root.0,
        row.body.context.publication_plan
    );
    parent.consensus_root = root.0;
    let record = metis_protocol::normal::PublicReplay::reconstruct(
        row.header,
        row.body,
        source.original().to_vec().try_into()?,
        schedule,
    )?;
    let bytes = record.inputs().as_ssz_bytes();
    let stream = compact::uncompressed_stream(&[compact::project(&bytes, None)]);
    let blobs = vec![common::pack_blob(&stream)];
    let hashes = [blob_versioned_hash(&blobs[0])?];
    let network = m.network_instance_id;
    let mut alt = m.clone();
    alt.last_block_id = record.block_id().into();
    alt.auth_list_commitment = append_auth_height(
        initial_auth_list_commitment(network, ProtocolVersion::V1, 1, 1, m.parent_block_id),
        1,
        &record.auth_roots(),
    )?;
    alt.replay_commitment = append_replay_height(
        initial_replay_commitment(network, 1, 1, m.parent_block_id),
        record.inputs(),
    )?;
    alt.encoded_length = stream.len() as u64;
    alt.blob_hashes_root = blob_hash_root(&hashes);
    assert_ne!(alt.replay_commitment, m.replay_commitment);
    assert_ne!(alt.last_block_id, m.last_block_id);
    assert_ne!(alt.id(), m.id());
    let statement = alt.bind_replay_with(
        schedule,
        alt.id(),
        (&hashes, &blobs),
        opening,
        MAX_BATCH_BYTES,
        |r| {
            assert_eq!(r.as_ssz_bytes(), bytes);
            Ok(())
        },
    )?;
    assert_eq!(statement, alt.statement());
    Ok(alt)
}

fn check_children(count: usize, version: ProtocolVersion) -> Result<()> {
    let backlog: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/backlog-ranges.json"
    ))?;
    let range: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/current-range.json"
    ))?;
    let config: ProofConfig = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/settlement-config.json"
    ))?;
    let facts: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/history-facts.json"
    ))?;
    // This aggregation fixture models a verified registration at the
    // last fact in the second batch. It shares the fact vector's L1.
    let last: HistoryFact = serde_json::from_value(facts["Batches"][1]["Facts"][0].clone())?;
    assert_eq!(last.slot, 256);
    let registration = HistoryCheckpoint {
        network: serde_json::from_value(facts["EthereumGenesis"].clone())?,
        instance: B256::repeat_byte(2),
        epoch: 8,
        slot: last.slot,
        block_root: last.beacon_root,
        state_root: B256::repeat_byte(3),
        history_version: HistoryVersion::V1,
    };
    let mut manifests = backlog["Ranges"].as_array().unwrap()[..count.min(2)]
        .iter()
        .map(|v| BatchManifest::decode(&hex::decode(v["Manifest"].as_str().unwrap())?))
        .collect::<Result<Vec<_>>>()?;
    // Beyond the two signed Batches, model distinct, connected openings
    // solely to exercise the maximum dependency list at the aggregation layer.
    for i in 2..count {
        let mut m = manifests.last().unwrap().clone();
        m.start_height += 1;
        m.end_height += 1;
        m.start_execution_time += 1;
        m.end_execution_time += 1;
        m.parent_block_id = m.last_block_id;
        m.last_block_id = B256::repeat_byte(i as u8);
        manifests.push(m);
    }
    let activation = |timestamp| {
        Schedule::new(
            ProtocolVersion::V1,
            990,
            vec![ProtocolUpgrade { timestamp, version }],
        )
    };
    let plan = if version == ProtocolVersion::V1 {
        Schedule::new(version, 0, vec![])?
    } else {
        // Admission-only V2 fixture. Both plans select V2 for this whole span.
        for (m, time) in manifests.iter_mut().zip([1002, 1099]) {
            m.start_execution_time = time;
            m.end_execution_time = time;
        }
        activation(1000)?
    };
    let commitments = RangeCommitments::from_manifests(&manifests)?;
    let h1 = HistoryVersion::V1;
    let mut public =
        SettlementPublicValues::decode(&hex::decode(range["publicValues"].as_str().unwrap())?)?;
    let mut post = Vec::new();
    for item in &backlog["Ranges"].as_array().unwrap()[..count.min(2)] {
        let p = &item["Post"];
        public.post.consensusHeight = p["H"].as_u64().unwrap();
        public.post.executionHeight = p["E"].as_u64().unwrap();
        public.post.consensusBlockID = serde_json::from_value(p["BlockID"].clone())?;
        public.post.consensusStateRoot = serde_json::from_value(p["ConsensusRoot"].clone())?;
        public.post.executionBlockHash = serde_json::from_value(p["ExecutionHash"].clone())?;
        public.post.executionStateRoot = serde_json::from_value(p["ExecutionRoot"].clone())?;
        post.push(keccak256(public.post.abi_encode()));
    }
    for m in manifests.iter().skip(2) {
        public.post.consensusHeight = m.end_height;
        public.post.consensusBlockID = m.last_block_id;
        post.push(keccak256(public.post.abi_encode()));
    }
    if version != ProtocolVersion::V1 {
        public.scheduleCommitment =
            metis_protocol::proof_artifact::schedule_commitment(&plan, version)?;
    }
    let prefix = public.witness_schedule(version, &plan)?;
    public.historyCheckpointID = registration.id()?;
    public.proofConfigHash = config.hash(version, DACodecVersion::V1)?;
    public.batchCommitment = commitments.batch_commitment;
    public.replayCommitment = commitments.replay_commitment;
    public.rangePublicationCommitment = commitments.range_publication_commitment;
    let parent = keccak256(public.parent.abi_encode());
    let route = SettlementRoute {
        address: Address::repeat_byte(2),
        network: public.network,
        instance: public.instance,
        registry: Address::repeat_byte(3),
        registry_code_hash: B256::repeat_byte(4),
        history: HistoryRoute {
            genesis_hash: registration.network,
            history_instance: registration.instance,
        },
    };
    let witness = HistoryWitness {
        registry: route.registry,
        registration,
    };
    let approved = ApprovedProgram {
        verifier: Address::repeat_byte(5),
        protocol_version: version,
        enabled: true,
        aggregation: ProgramRoute {
            program_id: config.settlement_program.aggregationProgramID.0,
            verifying_key_id: config.settlement_program.verificationKeyCommitment.0,
            format_id: config.settlement_program.backendJournalSchema.0,
        },
        children: [STATE, DATA_AVAILABILITY, PUBLIC_SIGNATURE_RANGE, HISTORY]
            .into_iter()
            .map(|k| {
                (
                    k,
                    ProgramRoute {
                        program_id: [k; 32],
                        verifying_key_id: [10 + k; 32],
                        format_id: [20 + k; 32],
                    },
                )
            })
            .collect(),
        config,
    };
    let inputs =
        |first: &BatchManifest, last: &BatchManifest, id: B256, anchor: B256, statement: B256| {
            TaskInputs {
                network: public.network.0,
                settlement: public.instance.0,
                protocol_version: version,
                start_height: first.start_height,
                end_height: last.end_height,
                parent_block_id: first.parent_block_id.0,
                last_block_id: last.last_block_id.0,
                parent_anchor: anchor.0,
                batch_ref: id.0,
                history_checkpoint: public.historyCheckpointID.0,
                statement: statement.0,
                dependencies: Default::default(),
            }
        };
    let mut children = Vec::new();
    let mut batches = Vec::new();
    let mut anchor = parent;
    let mut union = HistoryFacts::default();
    for (index, m) in manifests.iter().enumerate() {
        let mut opened = HistoryFacts::default();
        opened.extend(serde_json::from_value::<Vec<HistoryFact>>(
            facts["Batches"][index.min(1)]["Facts"].clone(),
        )?)?;
        union.extend(opened.iter())?;
        let state = StateStatement {
            post_anchor: post[index].0,
            accumulator_in: initial_auth_list_commitment(
                public.network,
                version,
                m.start_height,
                m.end_height,
                m.parent_block_id,
            )
            .0,
            accumulator_out: m.auth_list_commitment.0,
            replay_in: initial_replay_commitment(
                public.network,
                m.start_height,
                m.end_height,
                m.parent_block_id,
            )
            .0,
            replay_out: m.replay_commitment.0,
            records: [0x11; 32],
            requests: [0x12; 32],
            authentication: opened
                .commitment(public.network, route.history.genesis_hash)?
                .0,
            schedule: public.scheduleCommitment.0,
        };
        let signature = SignaturePublicValues {
            network_instance_id: public.network,
            protocol_version: version,
            signature_proof_version: SignatureProofVersion::V1,
            start_height: m.start_height,
            end_height: m.end_height,
            parent_block_id: m.parent_block_id,
            last_block_id: m.last_block_id,
            auth_list_commitment: m.auth_list_commitment,
        };
        for (kind, digest) in [
            (STATE, state.commitment()?),
            (DATA_AVAILABILITY, m.statement().commitment()?),
            (PUBLIC_SIGNATURE_RANGE, signature.context_id()),
        ] {
            children.push(SettlementTask {
                kind,
                route: approved.children[&kind],
                inputs: inputs(
                    m,
                    m,
                    m.id(),
                    if kind == STATE { anchor } else { B256::ZERO },
                    digest,
                ),
            });
        }
        anchor = post[index];
        batches.push(SettlementBatch {
            manifest: m.clone(),
            state,
            facts: opened,
            da_schedule: prefix,
            signature_schedule: prefix,
        });
    }
    let history = route
        .verify_checkpoint(&public, &witness.registration, h1)?
        .statement(union.commitment(public.network, route.history.genesis_hash)?);
    let shared = |digest| {
        inputs(
            &manifests[0],
            manifests.last().unwrap(),
            public.batchCommitment,
            parent,
            digest,
        )
    };
    children.push(SettlementTask {
        kind: HISTORY,
        route: approved.children[&HISTORY],
        inputs: shared(history.commitment()?),
    });
    let mut task = SettlementTask {
        kind: SETTLEMENT_AGGREGATION,
        route: approved.aggregation,
        inputs: shared(
            public
                .statement(public.proofConfigHash, &plan, &manifests)?
                .commitment()?,
        ),
    };
    let programs = BTreeMap::from([(public.proofConfigHash, approved)]);
    let check =
        |plan: &Schedule, public: &_, task: &_, children: &[_], batches: &[_], history: &_| {
            SettlementApproval {
                schedule: plan,
                route: &route,
                programs: &programs,
            }
            .check_settlement(
                task,
                SettlementProofs {
                    public,
                    registered_version: h1,
                    witness: &witness,
                    history,
                    batches,
                    children,
                },
            )
        };
    bind_children(&mut task, &children)?;
    assert_eq!(task.inputs.dependencies.len(), 3 * count + 1);
    check(&plan, &public, &task, &children, &batches, &history)?;
    if version != ProtocolVersion::V1 {
        let candidate = activation(1001)?;
        let mut changed = public.clone();
        changed.scheduleCommitment =
            metis_protocol::proof_artifact::schedule_commitment(&candidate, version)?;
        let other = changed.witness_schedule(version, &candidate)?;
        for da in [true, false] {
            let mut swapped = batches.clone();
            if da {
                swapped[0].da_schedule = other;
            } else {
                swapped[0].signature_schedule = other;
            }
            assert_eq!(
                check(&plan, &public, &task, &children, &swapped, &history)
                    .unwrap_err()
                    .to_string(),
                "child context differs from approved schedule"
            );
        }
        // Rebind all three openings, child dependency IDs and the entire
        // replacement journal. Only the independent Host plan now differs.
        for (batch, group) in batches.iter_mut().zip(children.chunks_mut(3)) {
            batch.da_schedule = other;
            batch.signature_schedule = other;
            batch.state.schedule = changed.scheduleCommitment.0;
            group[0].inputs.statement = batch.state.commitment()?.0;
        }
        task.inputs.statement = changed
            .statement(changed.proofConfigHash, &candidate, &manifests)?
            .commitment()?
            .0;
        bind_children(&mut task, &children)?;
        check(&candidate, &changed, &task, &children, &batches, &history)?;
        assert_eq!(
            check(&plan, &changed, &task, &children, &batches, &history)
                .unwrap_err()
                .to_string(),
            "unexpected proof configuration, protocol boundary or schedule prefix"
        );
        return Ok(());
    }
    if count == 1 {
        let root = serde_json::from_value(backlog["Ranges"][0]["Post"]["ConsensusRoot"].clone())?;
        let m = other_parent(&manifests[0], root, prefix)?;
        let mut group = batches.clone();
        group[0].manifest = m.clone();
        let changed = std::slice::from_ref(&m);
        let commitments = RangeCommitments::from_manifests(changed)?;
        let mut claim = public.clone();
        claim.post.consensusBlockID = m.last_block_id;
        claim.batchCommitment = commitments.batch_commitment;
        claim.replayCommitment = commitments.replay_commitment;
        claim.rangePublicationCommitment = commitments.range_publication_commitment;

        // Rebind the outer journal and all task IDs, including the signature
        // context, so only the original State statement disagrees.
        let mut altered = children.clone();
        let mut aggregate = task.clone();
        for child in altered.iter_mut().chain([&mut aggregate]) {
            child.inputs.last_block_id = m.last_block_id.0;
            child.inputs.batch_ref = if matches!(child.kind, HISTORY | SETTLEMENT_AGGREGATION) {
                claim.batchCommitment.0
            } else {
                m.id().0
            };
        }
        altered[1].inputs.statement = m.statement().commitment()?.0;
        altered[2].inputs.statement = SignaturePublicValues {
            network_instance_id: m.network_instance_id,
            protocol_version: version,
            signature_proof_version: SignatureProofVersion::V1,
            start_height: 1,
            end_height: 1,
            parent_block_id: m.parent_block_id,
            last_block_id: m.last_block_id,
            auth_list_commitment: m.auth_list_commitment,
        }
        .context_id()
        .0;
        aggregate.inputs.statement = claim
            .statement(claim.proofConfigHash, &plan, changed)?
            .commitment()?
            .0;
        bind_children(&mut aggregate, &altered)?;
        assert_eq!(
            check(&plan, &claim, &aggregate, &altered, &group, &history)
                .unwrap_err()
                .to_string(),
            "State proof differs from Manifest, history facts or schedule"
        );
    }
    if count != 2 {
        let mut extra = batches.clone();
        extra.push(batches[0].clone());
        assert!(check(&plan, &public, &task, &children, &extra, &history).is_err());
        // Match the dependency and child counts, so the Batch count itself
        // must reject both ends of the interval before opening a Manifest.
        let wrong = if count == 1 { 0 } else { 65 };
        let mut groups = Vec::new();
        for _ in 0..wrong {
            groups.extend_from_slice(&children[..3]);
        }
        groups.push(children.last().unwrap().clone());
        bind_children(&mut task, &groups)?;
        assert_eq!(
            check(
                &plan,
                &public,
                &task,
                &groups,
                &vec![batches[0].clone(); wrong],
                &history
            )
            .unwrap_err()
            .to_string(),
            "incomplete settlement dependencies"
        );
        return Ok(());
    }
    let boundary = |timestamp| {
        Schedule::new(
            version,
            0,
            vec![ProtocolUpgrade {
                timestamp,
                version: ProtocolVersion(2),
            }],
        )
    };
    let end = manifests[1].end_execution_time;
    check(
        &boundary(end + 1)?,
        &public,
        &task,
        &children,
        &batches,
        &history,
    )?;
    assert!(
        check(
            &boundary(end)?,
            &public,
            &task,
            &children,
            &batches,
            &history
        )
        .is_err()
    );
    let mut incomplete = public.clone();
    incomplete.rangePublicationCommitment =
        range_publication_commitment(commitments.range, &[U256::ONE, U256::ZERO]);
    assert!(incomplete.claim(&manifests).is_err());
    for wrong in [
        vec![manifests[0].clone()],
        vec![manifests[0].clone(); 2],
        vec![manifests[1].clone(), manifests[0].clone()],
    ] {
        assert!(public.claim(&wrong).is_err());
    }
    assert!(check(&plan, &public, &task, &children[..6], &batches, &history).is_err());

    // Recompute dependencies even for the malformed children. Rejection
    // must depend on the semantic mismatch, not stale TaskIDs alone.
    for index in [1, 2, 3, 4, 5, 6] {
        children[index].inputs.statement[0] ^= 1;
        bind_children(&mut task, &children)?;
        assert!(check(&plan, &public, &task, &children, &batches, &history).is_err());
        children[index].inputs.statement[0] ^= 1;
    }
    for case in [
        "parent",
        "prefix",
        "client DA",
        "client signature",
        "vk",
        "program",
        "format",
        "terminal",
        "checkpoint",
        "state",
        "union",
        "order",
        "batch",
    ] {
        let mut children = children.clone();
        let mut batches = batches.clone();
        match case {
            "client DA" => {
                batches[0].da_schedule = metis_protocol::ReplaySchedule::client(public.network)
            }
            "client signature" => {
                batches[1].signature_schedule =
                    metis_protocol::ReplaySchedule::client(public.network)
            }
            "parent" => children[3].inputs.parent_anchor[0] ^= 1,
            "prefix" => {
                batches[0].state.schedule[0] ^= 1;
                children[0].inputs.statement = batches[0].state.commitment()?.0;
            }
            "vk" => children[2].route.verifying_key_id[0] ^= 1,
            "program" => children[1].route.program_id[0] ^= 1,
            "format" => children[1].route.format_id[0] ^= 1,
            "terminal" => {
                batches[1].state.post_anchor[0] ^= 1;
                children[3].inputs.statement = batches[1].state.commitment()?.0;
            }
            "checkpoint" => children[4].inputs.history_checkpoint[0] ^= 1,
            "state" => {
                batches[0].state.authentication[0] ^= 1;
                children[0].inputs.statement = batches[0].state.commitment()?.0;
            }
            "union" => {
                batches[0].facts = batches[1].facts.clone();
                batches[0].state.authentication = batches[1].state.authentication;
                children[0].inputs.statement = batches[0].state.commitment()?.0;
            }
            "order" => children.swap(1, 4),
            "batch" => children[6].inputs.batch_ref = manifests[0].id().0,
            _ => unreachable!(),
        }
        bind_children(&mut task, &children)?;
        let err = check(&plan, &public, &task, &children, &batches, &history)
            .expect_err(case)
            .to_string();
        match case {
            "terminal" => assert_eq!(err, "wrong terminal State anchor"),
            "program" | "vk" | "format" => {
                assert_eq!(err, "unapproved settlement child task or route")
            }
            "client DA" | "client signature" => {
                assert_eq!(err, "child context differs from approved schedule")
            }
            _ => (),
        }
    }
    bind_children(&mut task, &children)?;
    check(&plan, &public, &task, &children, &batches, &history)
}
