#[path = "../../test-support/archive.rs"]
mod archive;
#[path = "../../test-support/history.rs"]
mod history;
use alloy_primitives::{B256, Bytes};
use alloy_rlp::{Header, PayloadView, decode_exact, encode};
use anyhow::{Context, Result, ensure};
use archive::Fixture;
use metis_da_blob::settlement::SettlementRoute;
use metis_execution_stf::{Public, normal, replay};
use metis_protocol::l1::history::{HistoryFact, HistoryFacts};
use metis_protocol::l1::{Anchor, Authority, Finality, authenticate, decode_authority, successor};
use metis_protocol::normal::{
    INVALID_EXECUTION_BLOCK_SIZE, INVALID_EXECUTION_HASH, INVALID_TRANSACTION, Input, ReplayRecord,
};
use ssz::Decode;
use std::path::Path;

/// Reads an Authority file of an archive, a snapshot or a run as the node
/// does: a file that repeats a name is rejected, where a plain JSON value
/// would keep the last one.
fn authority_file(raw: &[u8]) -> Result<Authority> {
    Authority::from_json(&decode_authority(raw)?)
}

fn rlp_list(mut raw: &[u8]) -> Result<Vec<&[u8]>> {
    let PayloadView::List(items) = Header::decode_raw(&mut raw)? else {
        anyhow::bail!("expected RLP list");
    };
    ensure!(raw.is_empty(), "trailing RLP data");
    Ok(items)
}

fn encode_raw_list(items: &[&[u8]]) -> Vec<u8> {
    let mut encoded = Vec::new();
    Header {
        list: true,
        payload_length: items.iter().map(|item| item.len()).sum(),
    }
    .encode(&mut encoded);
    for item in items {
        encoded.extend_from_slice(item);
    }
    encoded
}

#[test]
fn oversized_execution_block() -> Result<()> {
    check_execution_penalty("oversized.json.gz", INVALID_EXECUTION_BLOCK_SIZE, true)
}

#[test]
fn oversized_wrong_hash_archive() -> Result<()> {
    check_execution_penalty(
        "oversized-wrong-hash.json.gz",
        INVALID_EXECUTION_BLOCK_SIZE,
        false,
    )
}

#[test]
fn wrong_hash_archive() -> Result<()> {
    check_execution_penalty("wrong-hash.json", INVALID_EXECUTION_HASH, false)
}

fn execution_vector(name: &str) -> Result<serde_json::Value> {
    history::read(
        &Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../spec/testvectors/execution-parameters")
            .join(name),
    )
}

#[test]
#[ignore = "requires the two Prepared Batches from settlement-live.sh snapshot"]
fn exported_snapshot_batches() -> Result<()> {
    use metis_da_blob::{BLOB_BYTES, manifest::BatchManifest};
    use metis_protocol::{ProtocolVersion, ReplaySchedule};
    use ssz::Encode;
    use std::io::{BufRead, BufReader};
    let run = std::path::PathBuf::from(std::env::var("METIS_SNAPSHOT_RUN")?);
    let read = |file: &str| -> Result<serde_json::Value> {
        Ok(serde_json::from_slice(&std::fs::read(run.join(file))?)?)
    };
    let authority = authority_file(&std::fs::read(run.join("authority.json"))?)?;
    let evidence = read("evidence.json")?;
    let initial = authenticate(authority.as_json(), &evidence)?;
    let identity: replay::GenesisIdentity = serde_json::from_value(read("manifest.json")?)?;
    let inputs = read("both.json")?;
    let version = ProtocolVersion::V1;
    let schedule = ReplaySchedule::client(identity.instance);
    // This is the authenticated Go snapshot, independent of the H0 replay.
    let snapshot = read("approved-parent.json")?;
    let hash = |key: &str| serde_json::from_value::<B256>(snapshot[key].clone());
    let approved = replay::ParentState {
        instance: identity.instance,
        chain_id: identity.chain_id,
        execution_genesis: 0,
        outbox_domain: None,
        authority: authority.clone(),
        head: common_head(&snapshot["Head"])?,
        published: hash("Published")?.0,
        applied: replay::Applied::Root(hash("Applied")?.0),
        published_auth_version: version.rules()?.auth_version.0,
        origin_storage_root: Some(hash("OriginStorageRoot")?),
        outbox: None,
    };
    assert_eq!((approved.head.h, approved.head.e), (2, 1));
    let reopen = |state: replay::ParentState| -> Result<_> {
        let h = state.head.h;
        let el = if h < 4 { 1 } else { 4 };
        let signed = ReplayRecord::decode_canonical(&std::fs::read(run.join(format!("{h}.ssz")))?)?;
        let mut published = initial.clone();
        // Only a NORMAL publishes the verified successor. H2 and H3
        // leave the checkpoint at A even though they attempted B.
        for height in [1, 4].into_iter().filter(|height| *height <= h) {
            published = successor(
                authority.as_json(),
                &published,
                &read(&format!("{height}.history.json"))?,
            )?;
        }
        let opening = replay::ParentOpening {
            consensus: signed.header.clone(),
            execution: decode_exact(&std::fs::read(run.join(format!("{el}.header.rlp")))?)?,
            published,
        };
        replay::StateParent::from_approved(schedule, state, opening)
    };
    let mut wrong = approved.clone();
    wrong.head.time += 1;
    assert!(reopen(wrong).is_err());
    let mut wrong = approved.clone();
    wrong.instance.0[0] ^= 1;
    assert!(reopen(wrong).is_err());
    let mut cold = reopen(approved.clone())?.batch(version, 5)?;
    let mut parent = replay::RangeReplay::from_genesis(
        genesis_head(&read("commitments.json")?, initial.time)?,
        identity,
        None,
        authority.clone(),
        &evidence,
    )?
    .into_state();
    let mut lines = BufReader::new(std::fs::File::open(run.join("both.jsonl"))?).lines();
    let mut facts = HistoryFacts::default();
    let batches = inputs["Prepared"].as_array().unwrap();
    assert_eq!(
        inputs["PublishedOpenings"].as_array().unwrap().len(),
        batches.len()
    );
    assert_eq!(batches.len(), 2);
    for (i, p) in batches.iter().enumerate() {
        let m = &p["Manifest"];
        let end = m["endHeight"].as_u64().unwrap();
        let manifest: BatchManifest = serde_json::from_value(m.clone())?;
        let hashes: Vec<B256> = serde_json::from_value(p["BlobVersionedHashes"].clone())?;
        let packed = std::fs::read(run.join(["../first.blobs", "../next.blobs"][i]))?;
        let (blobs, tail) = packed.as_chunks::<BLOB_BYTES>();
        assert!(tail.is_empty());
        let mut recovered = Vec::new();
        manifest.bind_replay_with(
            schedule,
            serde_json::from_value(p["ID"].clone())?,
            (&hashes, blobs),
            &serde_json::from_value(inputs["PublishedOpenings"][i].clone())?,
            metis_da_blob::manifest::MAX_BATCH_BYTES,
            |record| {
                recovered.push(record.as_ssz_bytes());
                Ok(())
            },
        )?;
        // The first field's tail holds the extent, codec and count. All
        // three H3–5 shards must lie in the same authenticated Segment.
        let count = u32::from_le_bytes(blobs[0][7..11].try_into()?);
        assert_eq!(count, [2, 3][i]);
        assert_eq!(recovered.len(), count as usize);
        let mut recovered = recovered.into_iter();
        let mut batch = parent.batch(version, end)?;
        assert_eq!(batch.head(), &common_head(&p["Parent"])?);
        let mut parts = HistoryFacts::default();
        let mut last = None;
        for h in m["startHeight"].as_u64().unwrap()..=end {
            let line = lines.next().context("missing transition")??;
            let transition: serde_json::Value = serde_json::from_str(&line)?;
            let input: Bytes = serde_json::from_value(transition["Replay"].clone())?;
            assert_eq!(recovered.next().unwrap(), input.as_ref());
            let out = batch
                .advance_export(line.as_bytes())
                .with_context(|| format!("H{h}"))?;
            assert_eq!(out.head.h, h);
            if i == 1 {
                if h == 5 {
                    let mut missing = transition;
                    missing["Header"] = "0x".into();
                    assert!(cold.advance_export(&serde_json::to_vec(&missing)?).is_err());
                    assert_eq!(cold.head().h, 4);
                }
                let parent = cold.head().clone();
                let step = cold.advance_export(line.as_bytes())?;
                assert_eq!(step.head, out.head);
                assert_eq!(step.block, out.block);
                assert_eq!(step.auth_roots, out.auth_roots);
                let shard = cold.seal_shard()?;
                assert_eq!(shard.start, h);
                if h == 3 || h == 5 {
                    assert_eq!(step.head.e, parent.e);
                    assert_eq!(step.head.execution_hash, parent.execution_hash);
                    assert_eq!(step.head.execution_root, parent.execution_root);
                }
                parts.extend(shard.facts.iter())?;
                if h < end {
                    let mut wrong = shard.post.clone();
                    wrong.applied = other_applied(wrong.applied);
                    assert!(reopen(wrong)?.resume(&shard).is_err());
                    cold = reopen(shard.post.clone())?.resume(&shard)?;
                }
                last = Some(shard);
            }
        }
        assert!(recovered.next().is_none());
        let shard = batch.seal_shard()?;
        assert_eq!(
            shard.cumulative.replay,
            serde_json::from_value::<B256>(m["replayCommitment"].clone())?
        );
        assert_eq!(
            shard.cumulative.auth,
            serde_json::from_value::<B256>(m["authListCommitment"].clone())?
        );
        assert_eq!(
            B256::from(shard.post.head.block_id),
            serde_json::from_value::<B256>(m["lastBlockId"].clone())?
        );
        facts.extend(shard.facts.iter())?;
        if i == 0 {
            assert_eq!(shard.post, approved);
        } else {
            let last = last.context("missing snapshot suffix")?;
            assert_eq!(last.cumulative, shard.cumulative);
            assert_eq!(last.post, shard.post);
            assert_eq!(parts, shard.facts);
            assert_eq!(shard.post.head, common_head(&inputs["Post"])?);
        }
        parent = batch.finish_batch()?;
    }
    cold.finish_batch()?;
    assert!(lines.next().is_none());
    assert!(facts.iter().eq(serde_json::from_value::<Vec<HistoryFact>>(
        inputs["Facts"].clone()
    )?));
    Ok(())
}

#[test]
fn scheduled_hub_backlog() -> Result<()> {
    use metis_protocol::{ProtocolVersion, ReplaySchedule, Schedule, normal::ReplayInputs};
    let v = execution_vector("scheduled-backlog.json.gz")?;
    let rows = &v["Rows"];
    let authority = authority_file(include_bytes!("../../../spec/genesis/authority.json"))?;
    let evidence = serde_json::from_str(include_str!("../../../spec/genesis/evidence.json"))?;
    let identity: replay::GenesisIdentity =
        serde_json::from_str(include_str!("../../../spec/genesis/manifest.json"))?;
    let initial = || authenticate(authority.as_json(), &evidence);
    let genesis = genesis_head(
        &serde_json::from_str(include_str!("../../../spec/genesis/commitments.json"))?,
        initial()?.time,
    )?;
    let upgrades: Vec<metis_protocol::ProtocolUpgrade> =
        serde_json::from_value(v["Upgrades"].clone())?;
    let field = |i: usize, key: &str| serde_json::from_value::<Bytes>(rows[i][key].clone());
    let reopen = |state: &replay::ParentState| -> Result<_> {
        let index = state.head.h as usize - 1;
        let cl = ReplayInputs::from_ssz_bytes(&field(index, "Replay")?).unwrap();
        // H2 and H3 advanced CL only. Both retain the V1 execution header.
        Ok(replay::ParentOpening {
            consensus: cl.header,
            execution: decode_exact(&field(if index < 3 { 0 } else { index }, "Header")?)?,
            published: initial()?,
        })
    };
    let mut post = None;
    for (i, end) in [1, 2, 5].into_iter().enumerate() {
        let version = ProtocolVersion(i as u32 + 1);
        let plan = Schedule::new(
            identity.protocol_version,
            genesis.time,
            upgrades[..i].to_vec(),
        )?;
        let prefix: B256 = serde_json::from_value(v["Prefixes"][i].clone())?;
        let verify = |hash| ReplaySchedule::from_witness(identity.instance, version, hash, &plan);
        assert!(verify(B256::ZERO).is_err());
        let schedule = verify(prefix)?;
        let parent = match post.take() {
            None => replay::StateParent::from_witness_genesis(
                schedule,
                genesis.block_id.into(),
                genesis.clone(),
                identity,
                None,
                authority.clone(),
                &evidence,
            )?,
            Some(state) => {
                let opening = reopen(&state)?;
                replay::StateParent::from_approved(schedule, state, opening)?
            }
        };
        // A verified prefix cannot supply a release the client lacks.
        #[cfg(not(metis_test_versions))]
        if version == ProtocolVersion(2) {
            let error = parent.batch(version, end).err().context("accepted V2")?;
            assert_eq!(error.to_string(), "unsupported protocol version 2");
            return Ok(());
        }
        let mut batch = parent.batch(version, end)?;
        for h in (i as u64 + 1)..=end {
            let j = h as usize - 1;
            if h == 4 {
                let mixed: Bytes = serde_json::from_value(rows[j]["Requests"][0].clone())?;
                assert_eq!(mixed[0], 0x70);
                let items = metis_protocol::hub::decode_prefix_with(&mixed[1..], |_| schedule)?;
                assert_eq!(items.len(), 2);
                for (item, (seq, height, amount, ver)) in
                    items.iter().zip([(17, 1, 1, 1), (18, 4, 2, 3)])
                {
                    assert_eq!(
                        (item.sequence, item.enqueuedHeight, item.amount),
                        (seq, height, amount)
                    );
                    assert_eq!(
                        plan.version_at(item.enqueuedExecutionTime),
                        ProtocolVersion(ver)
                    );
                }
            }
            let step = batch.advance_export(&serde_json::to_vec(&rows[j])?)?;
            assert_eq!(step.head, common_head(&v["Heads"][j])?);
            assert_eq!(step.block.is_some(), matches!(h, 1 | 4 | 5));
            let shard = batch.seal_shard()?;
            if h < end {
                let opening = reopen(&shard.post)?;
                batch = replay::StateParent::from_approved(schedule, shard.post.clone(), opening)?
                    .resume(&shard)?;
            } else {
                let manifest = &v["Batches"][i];
                assert_eq!(
                    shard.cumulative.replay,
                    serde_json::from_value::<B256>(manifest["replayCommitment"].clone())?
                );
                assert_eq!(
                    shard.cumulative.auth,
                    serde_json::from_value::<B256>(manifest["authListCommitment"].clone())?
                );
                post = Some(shard.post);
            }
        }
        batch.finish_batch()?;
    }
    Ok(())
}

// Single-height fixtures that have not published a successor share the
// source archive's authenticated Genesis anchor.
fn initial_source() -> Result<Anchor> {
    let archive = Fixture::open("../../spec/testvectors/source-history.tar.gz".into(), None)?;
    let authority = authority_file(&archive.read("authority.json")?)?;
    let evidence = serde_json::from_slice(&archive.read("evidence.json")?)?;
    authenticate(authority.as_json(), &evidence)
}

#[test]
fn outbox_execution_checkpoints() -> Result<()> {
    let published = initial_source()?;
    let v = execution_vector("penalty-transitions.json.gz")?;
    let expected: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/bridge/outbox-execution.json"
    ))?;
    let field = |object: &serde_json::Value, key: &str| {
        serde_json::from_value::<Bytes>(object[key].clone())
    };
    let disabled = &v["Disabled"];
    let raw = field(disabled, "Record")?;
    let record = ReplayRecord::decode_canonical(&raw)?;
    assert_eq!(record.body.da_gas_price, v["Price"].as_u64().unwrap());
    let context = |publication_plan| -> Result<_> {
        Ok(replay::ReplayContext {
            schedule: metis_protocol::ReplaySchedule::client(
                record.header.network_instance_id.into(),
            ),
            chain_id: expected["Source"]["SourceChainId"].as_u64().unwrap(),
            execution_genesis: 0,
            outbox_domain: Some(serde_json::from_value(v["Domain"].clone())?),
            publication_plan,
            updated_source: None,
            projection: None,
            origin_storage_root: None,
            published: &published,
        })
    };
    assert!(field(&expected, "Disabled")?.is_empty());
    assert!(disabled["Requests"].is_null());
    let (_, block) = replay::verify(
        &record.body.context.parent,
        context(record.body.context.publication_plan.into())?,
        &raw,
        &field(disabled, "Witness")?,
        &field(disabled, "Header")?,
        &[],
    )?;
    assert!(block.is_some());
    // This separate enabled parent uses the same deployment. Replay the
    // unchanged H1 directly. The shard below replays the H2 pause and UPDATE.
    let row = &v["Rows"][0];
    let input =
        metis_protocol::normal::ReplayInputs::from_ssz_bytes(&field(row, "Replay")?).unwrap();
    let requests = [field(&expected, "Unchanged")?];
    assert_eq!(serde_json::to_value(&requests)?, row["Requests"]);
    assert_eq!(
        v["Rows"][1]["Requests"],
        serde_json::json!([expected["Paused"]])
    );
    let verified = replay::verify_unsigned(
        &input.body.context.parent.clone(),
        context(input.body.context.publication_plan.into())?,
        input,
        &field(row, "Witness")?,
        &field(row, "Header")?,
        &requests,
    )?;
    assert_eq!(verified.head, common_head(&v["Parent"])?);
    Ok(())
}

/// A shard sealed before the first NORMAL is resumed from the openings of
/// its last height. The execution head is then still that of Genesis, at
/// height zero or above it, and the parent holds no L1Origin storage root.
#[test]
fn resume_before_first_normal() -> Result<()> {
    use metis_protocol::{ProtocolVersion, ReplaySchedule};
    let archive = Fixture::open(
        Path::new("../../spec/testvectors/source-history.tar.gz").to_path_buf(),
        None,
    )?;
    let authority = authority_file(&archive.read("authority.json")?)?;
    let evidence: serde_json::Value = serde_json::from_slice(&archive.read("evidence.json")?)?;
    let version = ProtocolVersion::V1;
    let cases = execution_vector("parent-before-normal.json.gz")?;
    let mut origins = vec![];

    for case in cases.as_array().context("parent cases")? {
        let name = case["Name"].as_str().context("case name")?;
        let bytes = |field: &str| serde_json::from_value::<Bytes>(case[field].clone());
        let row = |i: usize| serde_json::to_vec(&case["Rows"][i]);
        let identity = replay::GenesisIdentity {
            instance: serde_json::from_value(case["Instance"].clone())?,
            chain_id: case["ChainID"].as_u64().context("chain ID")?,
            protocol_version: version,
        };
        let execution_genesis = case["ExecutionGenesis"].as_u64().context("origin")?;
        let schedule = ReplaySchedule::client(identity.instance);
        let genesis = || -> Result<replay::StateReplay<'_>> {
            replay::RangeReplay::from_genesis(
                common_head(&case["Genesis"])?,
                identity,
                None,
                authority.clone(),
                &evidence,
            )?
            .into_state()
            .batch(version, 2)
        };

        let mut whole = genesis()?;
        let mut first = genesis()?;
        assert_eq!(whole.head().e, execution_genesis, "{name}");
        assert!(whole.advance_export(&row(0)?)?.block.is_none(), "{name}");
        first.advance_export(&row(0)?)?;
        let prior = first.seal_shard()?;
        assert_eq!(prior.post.head.e, execution_genesis, "{name}");
        assert_eq!(prior.post.origin_storage_root, None, "{name}");
        let replay::Applied::Root(applied) = prior.post.applied else {
            anyhow::bail!("{name}: a replay from Genesis lost its applied root");
        };

        let opened = replay::open_parent(
            schedule,
            authority.clone(),
            replay::ParentEvidence {
                header: &bytes("Header")?,
                execution_header: &bytes("ExecutionHeader")?,
                published: authenticate(authority.as_json(), &evidence)?,
                published_auth_version: version.rules()?.auth_version.0,
                source_frontier: &bytes("SourceFrontier")?,
                origin_nodes: serde_json::from_value(case["OriginNodes"].clone())?,
            },
        )?;
        let (state, opening) = opened.approve(replay::ParentApproval {
            block_id: prior.post.head.block_id,
            chain_id: identity.chain_id,
            execution_genesis,
            outbox_domain: None,
            outbox: prior.post.outbox,
            applied: Some(applied),
        })?;
        assert_eq!(state, prior.post, "{name}");

        let reopen = || {
            Ok::<_, anyhow::Error>(replay::ParentOpening {
                consensus: opening.consensus.clone(),
                execution: opening.execution.clone(),
                published: opening.published.clone(),
            })
        };
        let mut rest = replay::StateParent::from_approved(schedule, state.clone(), reopen()?)?
            .resume(&prior)?;
        let block = whole.advance_export(&row(1)?)?;
        assert!(block.block.is_some(), "{name}");
        assert_eq!(rest.advance_export(&row(1)?)?.head, block.head, "{name}");

        // The same height from folds the caller holds, with the bytes of the
        // row folded as given: the replay record, the Witness, the header and
        // its requests, as `metis_getReplayInput` serves them.
        let next = &case["Rows"][1];
        let field = |name: &str| serde_json::from_value::<Bytes>(next[name].clone());
        let requests: Vec<Bytes> = serde_json::from_value(next["Requests"].clone())?;
        let mut optimized = replay::StateParent::from_approved(schedule, state, reopen()?)?
            .resume_at(prior.batch, prior.cumulative)?;
        optimized.advance_encoded(
            &field("Replay")?,
            &field("Witness")?,
            &field("Header")?,
            &requests,
            next.get("Source"),
        )?;

        // Both shards end where the replay that never stopped ends: the
        // post-state and both cumulative commitments.
        let whole = whole.seal_shard()?;
        assert!(whole.post.origin_storage_root.is_some(), "{name}");

        for (path, shard) in [
            ("resumed", rest.seal_shard()?),
            ("optimized", optimized.seal_shard()?),
        ] {
            assert_eq!(shard.post, whole.post, "{name}: {path}");
            assert_eq!(
                (shard.batch, shard.initial, shard.cumulative),
                (whole.batch, prior.cumulative, whole.cumulative),
                "{name}: {path}"
            );
        }
        origins.push(execution_genesis);
    }

    assert!(origins.contains(&0) && origins.iter().any(|origin| *origin != 0));
    Ok(())
}

/// A successor supplied under `Finality::External` is the caller's to show
/// final. It is not published by a replay that has switched to the light
/// client, which asks for its History again.
#[test]
fn external_successor_not_kept_for_light_client() -> Result<()> {
    let history = Fixture::open(
        Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors/source-history.tar.gz"),
        None,
    )?;
    let read = |entry: &str| history.read(entry);
    let json =
        |entry: &str| -> Result<serde_json::Value> { Ok(serde_json::from_slice(&read(entry)?)?) };
    let authority = authority_file(&read("authority.json")?)?;
    let evidence = json("evidence.json")?;
    let initial = authenticate(authority.as_json(), &evidence)?;
    let identity: replay::GenesisIdentity = serde_json::from_value(json("manifest.json")?)?;
    let version = identity.protocol_version;
    let genesis = || {
        replay::RangeReplay::from_genesis(
            genesis_head(&json("commitments.json")?, initial.time)?,
            identity,
            None,
            authority.clone(),
            &evidence,
        )
    };

    // The evidence a caller that shows finality itself supplies: no
    // bootstrap, committee update or signature.
    let bare = |e: &serde_json::Value| {
        serde_json::json!({ "Evidence": { "light": { "version": e["light"]["version"], "data": {
            "finalized_header": e["light"]["data"]["finalized_header"],
        } }, "header": e["header"] } })
    };
    let advance =
        |replay: &mut replay::StateReplay<'_>, h: u64, history: Option<&serde_json::Value>| {
            let record = ReplayRecord::decode_canonical(&read(&format!("{h}.ssz"))?)?;
            let header = match (record.header.kind, record.body.predicate()) {
                (1, _) => read(&format!("{h}.header.rlp"))?,
                (3, 2) => read(&format!("{h}.candidate-header.rlp"))?,
                _ => vec![],
            };
            replay.advance(
                record.replay_inputs(),
                &read(&format!("{h}.witness.rlp"))?,
                &header,
                &[],
                history,
            )
        };

    // The UPDATE of height 2 is pending when the first Batch ends. Its
    // reduced History is none the light client accepts.
    let update = json("2.history.json")?;
    let mut first = genesis()?
        .into_state()
        .with_finality(Finality::External)
        .batch(version, 2)?;
    advance(
        &mut first,
        1,
        Some(&bare(&json("1.history.json")?["Evidence"])),
    )?;
    advance(&mut first, 2, Some(&bare(&update["Evidence"])))?;
    first.seal_shard()?;

    let mut second = first
        .finish_batch()?
        .with_finality(Finality::LightClient)
        .batch(version, 4)?;
    let error = advance(&mut second, 3, None)
        .err()
        .context("kept the successor")?;
    assert_eq!(error.to_string(), "missing authenticated publication");
    assert!(advance(&mut second, 3, Some(&bare(&update["Evidence"]))).is_err());

    // With the History the light client checks, the replay goes on to the
    // NORMAL that publishes the source, as one under the light client
    // throughout.
    advance(&mut second, 3, Some(&update))?;
    advance(&mut second, 4, None)?;

    let mut whole = genesis()?.into_state().batch(version, 4)?;
    for h in 1..=4 {
        let history = read(&format!("{h}.history.json"))
            .ok()
            .map(|raw| serde_json::from_slice::<serde_json::Value>(&raw))
            .transpose()?;
        advance(&mut whole, h, history.as_ref())?;
    }
    assert_eq!(second.seal_shard()?.post, whole.seal_shard()?.post);

    Ok(())
}

#[test]
fn exported_penalty_shards() -> Result<()> {
    use metis_protocol::{ProtocolVersion, ReplaySchedule, normal::ReplayInputs};
    use ssz::Encode;
    let v = execution_vector("penalty-transitions.json.gz")?;
    let archive = Fixture::open(
        Path::new("../../spec/testvectors/source-history.tar.gz").to_path_buf(),
        None,
    )?;
    let authority = authority_file(&archive.read("authority.json")?)?;
    let evidence = serde_json::from_slice(&archive.read("evidence.json")?)?;
    let genesis = || authenticate(authority.as_json(), &evidence);
    let field = |object: &serde_json::Value, field: &str| {
        serde_json::from_value::<Bytes>(object[field].clone())
    };
    let rows = v["Rows"].as_array().unwrap();
    let row = |i: usize| serde_json::to_vec(&rows[i]);
    let parent = ReplayInputs::from_ssz_bytes(&field(&rows[0], "Replay")?).unwrap();
    let domain: B256 = serde_json::from_value(v["Domain"].clone())?;
    let version = ProtocolVersion::V1;
    let auth_version = version.rules()?.auth_version.0;
    let checkpoint = |r: &serde_json::Value| -> Result<_> {
        let requests: Vec<Bytes> = serde_json::from_value(r["Requests"].clone())?;
        assert_eq!(requests.len(), 1);
        assert_eq!(requests[0][0], 0x71);
        metis_protocol::bridge::checkpoint(domain, &requests[0][1..])
    };
    let approved = replay::ParentState {
        instance: parent.header.network_instance_id.into(),
        chain_id: 761001,
        execution_genesis: 0,
        outbox_domain: Some(domain),
        authority: authority.clone(),
        head: common_head(&v["Parent"])?,
        published: genesis()?.value_root(authority.as_json(), auth_version)?,
        published_auth_version: auth_version,
        applied: replay::Applied::Root(serde_json::from_value::<B256>(v["Applied"].clone())?.0),
        origin_storage_root: Some(serde_json::from_value(v["OriginStorageRoot"].clone())?),
        outbox: checkpoint(&rows[0])?,
    };
    let open = || -> Result<_> {
        replay::RangeReplay::from_approved(
            approved.clone(),
            replay::ParentOpening {
                consensus: parent.header.clone(),
                execution: decode_exact(&field(&rows[0], "Header")?)?,
                published: genesis()?,
            },
        )
    };
    let mut signed = open()?;
    let mut full = open()?.into_state().batch(version, 3)?;
    let mut split = open()?.into_state().batch(version, 3)?;
    let mut facts = HistoryFacts::default();
    for i in 1..=2 {
        let step = &v["Signed"][i - 1];
        let raw = field(step, "Record")?;
        let r = ReplayRecord::decode_canonical(&raw)?;
        let source = rows[i].get("Source");
        let (header, req) = match r.header.kind {
            1 => (
                field(step, "Header")?,
                serde_json::from_value::<Vec<Bytes>>(step["Requests"].clone())?,
            ),
            3 => (
                field(step, "CandidateHeader")?,
                serde_json::from_value(step["CandidateRequests"].clone())?,
            ),
            _ => anyhow::bail!("unexpected signed result"),
        };
        assert_eq!(header, field(&rows[i], "Header")?);
        assert_eq!(serde_json::to_value(&req)?, rows[i]["Requests"]);
        assert_eq!(r.replay_inputs().as_ssz_bytes(), field(&rows[i], "Replay")?);
        let block = signed.advance(&raw, &field(step, "Witness")?, &header, &req, source)?;
        let original = full.advance_export(&row(i)?)?;
        assert_eq!(original.head, *signed.head());
        assert_eq!(original.block, block);
        if i == 1 {
            // Pause suppresses new sends, not the unchanged checkpoint.
            assert_eq!(rows[0]["Requests"], rows[1]["Requests"]);
            assert_eq!(checkpoint(&rows[1])?, approved.outbox);
            assert!(split.advance_export(&row(2)?).is_err());
            for key in ["Source", "BAL", "Witness"] {
                let mut bad = rows[i].clone();
                bad.as_object_mut().unwrap().remove(key);
                assert!(
                    split.advance_export(&serde_json::to_vec(&bad)?).is_err(),
                    "{key}"
                );
            }
            assert_eq!(split.head(), &approved.head);
        } else {
            assert_eq!((req[0][0], req[1][0]), (0x70, 0x71));
            assert_eq!(r.body.predicate(), INVALID_EXECUTION_HASH);
            assert!(block.is_none());
            let before = split.head().clone();
            for key in ["Header", "Requests"] {
                let mut bad = rows[i].clone();
                bad.as_object_mut().unwrap().remove(key);
                let err = split
                    .advance_export(&serde_json::to_vec(&bad)?)
                    .unwrap_err();
                assert!(
                    err.to_string().contains(&format!("missing field `{key}`")),
                    "{err}"
                );
                assert_eq!(split.head(), &before);
            }
            for (wrong, reason) in [
                (serde_json::json!([]), "request opening mismatch"),
                (serde_json::json!([req[1]]), "request opening mismatch"),
                (
                    serde_json::json!([req[1], req[0]]),
                    "invalid request family order",
                ),
                (
                    serde_json::json!([req[0], "0x7101"]),
                    "request opening mismatch",
                ),
            ] {
                let mut bad = rows[i].clone();
                bad["Requests"] = wrong;
                let err = split
                    .advance_export(&serde_json::to_vec(&bad)?)
                    .unwrap_err();
                assert_eq!(err.to_string(), reason);
                assert_eq!(split.head(), &before);
            }
        }
        let out = split.advance_export(&row(i)?)?;
        assert_eq!(out.head, original.head);
        assert_eq!(out.auth_roots, original.auth_roots);
        assert_eq!(out.block, original.block);
        let shard = split.seal_shard()?;
        facts.extend(shard.facts.iter())?;
        assert_eq!(shard.post, signed.parent_state()?);
        if i == 1 {
            let opening = replay::ParentOpening {
                consensus: r.header.clone(),
                execution: decode_exact(&header)?,
                published: successor(authority.as_json(), &genesis()?, source.unwrap())?,
            };
            split = replay::StateParent::from_approved(
                ReplaySchedule::client(approved.instance),
                shard.post.clone(),
                opening,
            )?
            .resume(&shard)?;
        } else {
            let whole = full.seal_shard()?;
            assert_eq!(shard.cumulative, whole.cumulative);
            assert_eq!(shard.post, whole.post);
            assert!(facts.iter().eq(whole.facts.iter()));
            assert!(facts.iter().eq(signed.take_history_facts().iter()));
            assert_eq!(shard.post.head, common_head(&v["Head"])?);
            assert_eq!(shard.post.outbox, approved.outbox);
        }
    }
    split.finish_batch()?;
    Ok(())
}

#[test]
fn maximum_transaction_penalty() -> Result<()> {
    let published = initial_source()?;
    for index in [0, 64] {
        let v = execution_vector(&format!("admission-{index}.json.gz"))?;
        let parent = common_head(&v["Parent"])?;
        let head = common_head(&v["Head"])?;
        let record: Bytes = serde_json::from_value(v["Record"].clone())?;
        let witness: Bytes = serde_json::from_value(v["Witness"].clone())?;
        let r = ReplayRecord::decode_canonical(&record)?;
        assert_eq!(r.body.predicate(), INVALID_TRANSACTION);
        assert_eq!(r.original_input.len(), 8 * 1024 * 1024);
        assert_eq!(r.body.da_gas_price, v["Price"].as_u64().unwrap());
        let domain = serde_json::from_value(v["Domain"].clone())?;
        let ctx = || replay::ReplayContext {
            schedule: metis_protocol::ReplaySchedule::client(r.header.network_instance_id.into()),
            chain_id: 761001,
            execution_genesis: 0,
            outbox_domain: Some(domain),
            published: &published,
            publication_plan: r.body.context.publication_plan.into(),
            updated_source: Some(r.body.context.publication_plan),
            projection: None,
            origin_storage_root: None,
        };
        let (signed, block) = replay::verify(&parent, ctx(), &record, &witness, &[], &[])?;
        assert_eq!(signed, head);
        assert!(block.is_none());
        let unsigned =
            replay::verify_unsigned(&parent, ctx(), r.replay_inputs(), &witness, &[], &[])?;
        assert_eq!(unsigned.head, head);
        assert_eq!(head.execution_root, parent.execution_root);
        assert_eq!(head.execution_hash, parent.execution_hash);
        assert_eq!(head.e, parent.e);
        assert!(unsigned.block.is_none());
        assert_eq!(unsigned.auth_roots.len(), 2);
        assert_eq!(
            unsigned.transaction_failure,
            Some(replay::TransactionFailure {
                index,
                reason: "nonce"
            })
        );
        for (header, requests) in [
            (&[1u8][..], vec![]),
            (&[][..], vec![Bytes::from_static(&[1])]),
        ] {
            let err = replay::verify_unsigned(
                &parent,
                ctx(),
                r.replay_inputs(),
                &witness,
                header,
                &requests,
            )
            .unwrap_err();
            assert_eq!(err.to_string(), "unexpected candidate opening");
        }
    }
    Ok(())
}

fn check_execution_penalty(name: &str, predicate: u8, hash_matches: bool) -> Result<()> {
    use metis_protocol::normal::ReplayInputs;
    use ssz::Encode;
    let v = execution_vector(name)?;
    let published = initial_source()?;
    let parent = common_head(&v["Parent"])?;
    let head = common_head(&v["Head"])?;
    let raw = |field: &str| serde_json::from_value::<Bytes>(v[field].clone());
    let record = raw("Record")?;
    let witness = raw("Witness")?;
    let header = raw("CandidateHeader")?;
    let requests: Vec<Bytes> = serde_json::from_value(v["Requests"].clone())?;
    assert_eq!(requests[0][0], metis_protocol::bridge::OUTBOX_REQUEST_TYPE);
    let r = ReplayRecord::decode_canonical(&record)?;
    assert_eq!(r.body.da_gas_price, v["Price"].as_u64().unwrap());
    assert_eq!(r.body.predicate(), predicate);
    assert_eq!(
        r.body.auction().unwrap().bid.execution_hash == alloy_primitives::keccak256(&header).0,
        hash_matches
    );
    let ctx = || replay::ReplayContext {
        schedule: metis_protocol::ReplaySchedule::client(r.header.network_instance_id.into()),
        chain_id: 761001,
        execution_genesis: 0,
        outbox_domain: Some(serde_json::from_value(v["Domain"].clone()).unwrap()),
        publication_plan: r.body.context.publication_plan.into(),
        updated_source: Some(r.body.context.publication_plan),
        projection: None,
        origin_storage_root: None,
        published: &published,
    };
    let (verified, block) = replay::verify(&parent, ctx(), &record, &witness, &header, &requests)?;
    assert_eq!(verified, head);
    assert_eq!(verified.execution_hash, parent.execution_hash);
    assert_eq!(verified.execution_root, parent.execution_root);
    assert_eq!(verified.e, parent.e);
    assert!(block.is_none());
    let da = raw("Replay")?;
    assert_eq!(da.as_ref(), r.replay_inputs().as_ssz_bytes());
    let input = ReplayInputs::from_ssz_bytes(&da).unwrap();
    let unsigned = replay::verify_unsigned(&parent, ctx(), input, &witness, &header, &requests)?;
    assert_eq!(unsigned.head, head);
    assert!(unsigned.block.is_none());
    assert!(!unsigned.auth_roots.is_empty());
    if !hash_matches {
        let wrong = raw("Misclassified")?;
        let alternate = ReplayRecord::decode_canonical(&wrong)?;
        assert_eq!(
            alternate.body.predicate(),
            if predicate == INVALID_EXECUTION_BLOCK_SIZE {
                INVALID_EXECUTION_HASH
            } else {
                INVALID_EXECUTION_BLOCK_SIZE
            }
        );
        let signed = replay::verify(&parent, ctx(), &wrong, &witness, &header, &requests);
        let unsigned = replay::verify_unsigned(
            &parent,
            ctx(),
            alternate.replay_inputs(),
            &witness,
            &header,
            &requests,
        );
        for err in [signed.err(), unsigned.err()] {
            assert_eq!(
                err.expect("misclassified execution accepted").to_string(),
                "candidate contradicts signed execution judgment",
                "{name}"
            );
        }
    }
    for (h, reqs) in [(&[][..], requests.as_slice()), (header.as_ref(), &[][..])] {
        assert!(replay::verify(&parent, ctx(), &record, &witness, h, reqs).is_err());
        assert!(
            replay::verify_unsigned(&parent, ctx(), r.replay_inputs(), &witness, h, reqs).is_err()
        );
    }
    Ok(())
}

#[test]
fn signed_open_parent_budget() -> Result<()> {
    let published = initial_source()?;
    let fixtures = execution_vector("stale-open.json.gz")?;
    let samples = fixtures.as_array().unwrap();
    let expected = [(1, 0), (2, 0), (3, 1), (3, 2), (3, 3), (3, 4), (3, 5)];
    assert_eq!(samples.len(), expected.len());
    for (v, kind) in samples.iter().zip(expected) {
        let record: Bytes = serde_json::from_value(v["Record"].clone())?;
        let witness: Bytes = serde_json::from_value(v["Witness"].clone())?;
        let r = ReplayRecord::decode_canonical(&record)?;
        assert_eq!((r.header.kind, r.body.predicate()), kind);
        let (header, requests) = if r.header.kind == 1 {
            (
                serde_json::from_value::<Bytes>(v["Header"].clone())?,
                serde_json::from_value::<Vec<Bytes>>(v["Requests"].clone())?,
            )
        } else {
            (Bytes::new(), Vec::new())
        };
        let ctx = || replay::ReplayContext {
            schedule: metis_protocol::ReplaySchedule::client(r.header.network_instance_id.into()),
            chain_id: 761001,
            execution_genesis: 0,
            outbox_domain: None,
            publication_plan: r.body.context.publication_plan.into(),
            updated_source: None,
            projection: None,
            origin_storage_root: None,
            published: &published,
        };
        let parent = &r.body.context.parent;
        let signed = replay::verify(parent, ctx(), &record, &witness, &header, &requests);
        let unsigned = replay::verify_unsigned(
            parent,
            ctx(),
            r.replay_inputs(),
            &witness,
            &header,
            &requests,
        );
        for err in [signed.err(), unsigned.err()] {
            assert_eq!(
                err.expect("stale budget accepted").to_string(),
                "Open differs from parent byte limit",
                "{kind:?}"
            );
        }
    }
    Ok(())
}

#[test]
fn signed_normals() -> Result<()> {
    for (sample, height, public) in [
        ("wallet-interval", 8, "normal-public.json"),
        ("full-block-interval", 6, "public.json"),
        ("state-block-interval", 6, "public.json"),
    ] {
        check(sample, height, public)?;
    }
    Ok(())
}
fn check(sample: &str, height: u64, public: &str) -> Result<()> {
    let dir = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors")
        .join(sample);
    let history = Fixture::open(dir.join("history.tar.gz"), None)?;
    let read = |name: &str| history.read(name);
    let r = ReplayRecord::from_ssz_bytes(&read(&format!("{height}.ssz"))?).unwrap();
    let parent = ReplayRecord::from_ssz_bytes(&read(&format!("{}.ssz", height - 1))?).unwrap();
    let input = Input::from_ssz_bytes(&r.original_input).unwrap();
    let txs: Vec<_> = input
        .transactions
        .iter()
        .map(|raw| Bytes::copy_from_slice(raw))
        .collect();
    let (header, withdrawals, requests) = if sample == "wallet-interval" {
        (
            Bytes::from(read(&format!("{height}.header.rlp"))?),
            vec![],
            vec![],
        )
    } else {
        let export: serde_json::Value =
            serde_json::from_slice(&std::fs::read(dir.join("normal.json"))?)?;
        (
            serde_json::from_value(export["Header"].clone())?,
            serde_json::from_value::<Vec<alloy_eips::eip4895::Withdrawal>>(
                export["Withdrawals"].clone(),
            )?,
            serde_json::from_value::<Vec<Bytes>>(export["Requests"].clone())?,
        )
    };
    let witness = read(&format!("{height}.witness.rlp"))?;
    let native = metis_protocol::native::NativeParent::open(
        metis_protocol::NetworkInstanceID(metis_protocol::Hash(r.header.network_instance_id)),
        metis_protocol::Hash(parent.header.consensus_root),
        &witness,
    )?;
    let authority = authority_file(&read("authority.json")?)?;
    let evidence = serde_json::from_slice(&read("evidence.json")?)?;
    let mut anchor = authenticate(authority.as_json(), &evidence)?;
    if sample == "wallet-interval" {
        let history = serde_json::from_slice(&read("1.history.json")?)?;
        anchor = successor(authority.as_json(), &anchor, &history)?;
    }
    let price = native.price(&anchor);
    let penalty = native.penalty_gwei();
    let hub = metis_protocol::addresses::L2_REQUEST_HUB;
    let mut items = Vec::new();
    let reveal_bytes = input.key_reveal_request_bytes();
    for prefix in &requests {
        if prefix.first() == Some(&metis_protocol::hub::KEY_REVEAL_TYPE) {
            ensure!(
                prefix[1..] == reveal_bytes,
                "key reveals differ from candidate"
            );
            continue;
        }
        ensure!(
            prefix.first() == Some(&metis_protocol::hub::REQUEST_TYPE),
            "unknown request"
        );
        items.extend(metis_protocol::hub::decode_prefix(&prefix[1..])?);
    }
    let effects = native.apply(
        &r.replay_inputs(),
        Some(&r.key_reveal_witnesses),
        &items,
        hub.0.0,
        None,
        None,
    )?;
    assert_eq!(effects.root.0, r.header.consensus_root);
    assert_eq!(effects.withdrawals, withdrawals);
    let context = || normal::Context {
        schedule: metis_protocol::ReplaySchedule::client(r.header.network_instance_id.into()),
        outbox_domain: None,
        parent_hash: parent.header.execution_hash.into(),
        execution_hash: r.header.execution_hash.into(),
        chain_id: 761001,
        execution_genesis: 0,
        da_price: price,
        penalty_gwei: penalty,
        projection: None,
        origin_storage_root: None,
        withdrawals: &withdrawals,
        key_reveal_bytes: &reveal_bytes,
        rewards: effects.rewards,
        consumed: effects.consumed,
        identities: &effects.identities,
        deposit_outcomes: &effects.deposit_outcomes,
        key_reveal_fees: &effects.key_reveal_fees,
    };
    let joint = || replay::ReplayContext {
        outbox_domain: None,
        schedule: metis_protocol::ReplaySchedule::client(r.header.network_instance_id.into()),
        chain_id: 761001,
        execution_genesis: 0,
        publication_plan: r.body.context.publication_plan.into(),
        updated_source: None,
        projection: None,
        origin_storage_root: None,
        published: &anchor,
    };
    let record = read(&format!("{height}.ssz"))?;
    let verify = |raw: &[u8]| {
        replay::verify(
            &parent.head(
                r.body.context.parent.e,
                r.body.context.parent.execution_root,
            ),
            joint(),
            raw,
            &witness,
            &header,
            &requests,
        )
    };
    if sample == "wallet-interval" {
        use ssz::Encode;
        let el: alloy_consensus::Header = decode_exact(&header)?;
        for mix in [
            B256::with_last_byte(1),
            {
                let mut first = B256::ZERO;
                first[0] = 1;
                first
            },
            B256::repeat_byte(0xff),
            B256::ZERO,
        ] {
            let mut bad = el.clone();
            if mix == B256::ZERO {
                bad.beneficiary.0.0[0] ^= 1;
            } else {
                bad.mix_hash = mix;
                let mut authenticated = context();
                authenticated.execution_hash = bad.hash_slow();
                assert_eq!(
                    normal::execute(authenticated, &encode(&bad), &txs, &witness)
                        .unwrap_err()
                        .to_string(),
                    "invalid Metis execution randomness or difficulty"
                );
            }
            assert_eq!(
                replay::verify(
                    &parent.head(
                        r.body.context.parent.e,
                        r.body.context.parent.execution_root
                    ),
                    joint(),
                    &record,
                    &witness,
                    &encode(&bad),
                    &requests
                )
                .unwrap_err()
                .to_string(),
                "candidate header environment mismatch"
            );
        }
        let mut wrong_number = el.clone();
        wrong_number.number += 1;
        let mut wrong_root = el;
        wrong_root.state_root = B256::ZERO;
        for (bad, reason) in [
            (wrong_number, "execution height mismatch"),
            (wrong_root, "execution root mismatch"),
        ] {
            let mut authenticated = context();
            authenticated.execution_hash = bad.hash_slow();
            assert_eq!(
                normal::execute(authenticated, &encode(&bad), &txs, &witness)
                    .unwrap_err()
                    .to_string(),
                reason
            );
        }
        let mut stale = joint();
        stale.origin_storage_root = Some(B256::ZERO);
        assert_eq!(
            replay::verify(
                &parent.head(
                    r.body.context.parent.e,
                    r.body.context.parent.execution_root
                ),
                stale,
                &record,
                &witness,
                &header,
                &requests
            )
            .unwrap_err()
            .to_string(),
            "L1Origin differs from authenticated parent mirror"
        );
        let mut wrong = ReplayRecord::from_ssz_bytes(&record).unwrap();
        wrong.body.context.open_time = u64::MAX - 7;
        wrong.body.context.execution_time = wrong.body.context.open_time;
        wrong.header.execution_time = wrong.body.context.execution_time;
        wrong.header.time = u64::MAX;
        wrong.body.auction_mut().unwrap().bid_deadline = wrong.body.context.open_time + 2;
        wrong.body.auction_mut().unwrap().selection_deadline =
            wrong.body.auction().unwrap().bid_deadline + 1;
        let id = wrong
            .body
            .auction()
            .unwrap()
            .open(&wrong.body.context)
            .auction_id();
        let a = wrong.body.auction_mut().unwrap();
        a.bid.auction_id = id.0;
        a.bid.payload = metis_protocol::payload::payload_commitment(id, a.descriptor, &[]).0;
        wrong.header.body_root = wrong.body.root();
        assert_eq!(
            verify(&wrong.as_ssz_bytes()).unwrap_err().to_string(),
            "invalid frozen Open context"
        );
        let mut wrong = ReplayRecord::from_ssz_bytes(&record).unwrap();
        wrong.signatures[1][0] ^= 1;
        assert_eq!(
            verify(&wrong.as_ssz_bytes()).unwrap_err().to_string(),
            "invalid native signature"
        );
    }
    let (_, result) = verify(&record)?;
    let result = result.expect("NORMAL result");
    let expected: Public = serde_json::from_slice(&std::fs::read(dir.join(public))?)?;
    assert_eq!(
        result.results,
        expected
            .results
            .into_iter()
            .map(|tx| tx.receipt)
            .collect::<Vec<_>>()
    );
    assert_eq!(result.environment, expected.environment.block);
    assert_eq!(
        (result.execution_gas, result.state_gas),
        (expected.execution_gas, expected.state_gas)
    );
    assert_eq!(
        result.post_root,
        alloy_rlp::decode_exact::<alloy_consensus::Header>(&header)?.state_root
    );
    assert_eq!(
        normal::execute(context(), &header, &txs[..1], &witness)
            .unwrap_err()
            .to_string(),
        "transaction root mismatch"
    );
    assert_eq!(
        normal::execute(
            context(),
            &header,
            &txs,
            &read(&format!("{}.witness.rlp", height - 1))?
        )
        .unwrap_err()
        .to_string(),
        "Witness parent mismatch"
    );
    Ok(())
}

/// Re-encode a changed preimage under the original Merkle proof.
fn changed_opening(
    witness: &[u8],
    instance: [u8; 32],
    namespace: u16,
    key: &[u8],
    omit: bool,
) -> Result<Option<Vec<u8>>> {
    use anyhow::Context;
    let mut sections = rlp_list(witness)?;
    let mut frontier = rlp_list(sections[2])?;
    let mut leaves = rlp_list(frontier[0])?;
    let mut domain = [0; 32];
    domain[..b"METIS_STATE_KEY".len()].copy_from_slice(b"METIS_STATE_KEY");
    let path = alloy_primitives::keccak256(
        [&domain[..], &instance, &namespace.to_le_bytes(), key].concat(),
    );
    for leaf in &mut leaves {
        let mut row = rlp_list(leaf)?;
        if decode_exact::<B256>(row[0])? != path {
            continue;
        }
        let mut corrupted = decode_exact::<Bytes>(row[2])?.to_vec();
        *corrupted.last_mut().context("empty opening")? ^= 1;
        if omit {
            corrupted.clear();
        }
        let encoded = encode(corrupted.as_slice());
        row[2] = &encoded;
        let raw = encode_raw_list(&row);
        *leaf = &raw;
        let leaf_bytes = encode_raw_list(&leaves);
        frontier[0] = &leaf_bytes;
        let frontier_bytes = encode_raw_list(&frontier);
        sections[2] = &frontier_bytes;
        return Ok(Some(encode_raw_list(&sections)));
    }
    Ok(None)
}

fn check_key_reveal_openings(
    range: &mut replay::RangeReplay,
    record: &[u8],
    instance: [u8; 32],
    sequence: u64,
    witness: &[u8],
    pending_required: bool,
) -> Result<()> {
    use anyhow::Context;
    let parent = range.head().clone();
    // Derive the request paths from spec/state/keyspace.json.
    for (namespace, name, required) in [
        (18u16, "request status", true),
        (23, "pending request", pending_required),
    ] {
        let change =
            |omit| changed_opening(witness, instance, namespace, &sequence.to_le_bytes(), omit);
        if !required {
            ensure!(
                change(true)?.is_none(),
                "unexpected {name} opening for terminal request"
            );
            continue;
        }
        for (omit, error) in [
            (true, "invalid native ledger SSZ"),
            (false, "native preimage commitment mismatch"),
        ] {
            let changed =
                change(omit)?.with_context(|| format!("missing expected {name} opening"))?;
            assert_eq!(
                range
                    .advance(record, &changed, &[], &[], None)
                    .unwrap_err()
                    .to_string(),
                error,
                "{name} opening"
            );
            assert_eq!(range.head(), &parent);
        }
    }
    Ok(())
}

fn check_key_reveal_evidence(
    range: &mut replay::RangeReplay,
    record: &[u8],
    r: &ReplayRecord,
    witness: &[u8],
) -> Result<()> {
    use anyhow::Context;
    use ssz::Encode;
    let parent = range.head().clone();
    let input = Input::from_ssz_bytes(&r.original_input).unwrap();
    let last = input.key_reveals.last().context("missing last reveal")?;
    check_key_reveal_openings(
        range,
        record,
        r.header.network_instance_id,
        last.sequence,
        witness,
        true,
    )?;
    let mut changed = ReplayRecord::from_ssz_bytes(record).unwrap();
    changed.signatures[0][0] ^= 1;
    let bad_signature = changed.as_ssz_bytes();
    changed.signatures[0][0] ^= 1;
    let mut substituted = changed.original_input.to_vec();
    *substituted.last_mut().unwrap() ^= 1;
    changed.original_input = substituted.try_into().unwrap();
    for (raw, error) in [
        (bad_signature, "invalid native signature"),
        (changed.as_ssz_bytes(), "unattributable reveal bytes"),
    ] {
        assert_eq!(
            range
                .advance(&raw, witness, &[], &[], None)
                .unwrap_err()
                .to_string(),
            error
        );
        assert_eq!(range.head(), &parent);
    }

    check_key_reveal_classifier(r, input, witness)
}

fn check_key_reveal_classifier(r: &ReplayRecord, input: Input, witness: &[u8]) -> Result<()> {
    use metis_protocol::{Hash, NetworkInstanceID, native::NativeParent};
    use metis_protocol::{
        key_reveal::{KeyRevealFaultLocator, KeyRevealFaultStage},
        normal::DecisionEvidence,
    };
    use ssz::Encode;
    let hub = metis_protocol::addresses::L2_REQUEST_HUB;
    let apply = |record: &ReplayRecord| {
        NativeParent::open(
            NetworkInstanceID(Hash(r.header.network_instance_id)),
            Hash(r.body.context.parent.consensus_root),
            witness,
        )?
        .apply(
            &record.replay_inputs(),
            Some(&record.key_reveal_witnesses),
            &[],
            hub.0.0,
            None,
            None,
        )
    };
    let first = input.key_reveals[0].clone();
    let second = input.key_reveals[1].clone();
    let mut zero = first.clone();
    zero.sequence = 0;
    let mut unconsumed = first.clone();
    unconsumed.sequence = input.key_reveals.len() as u64 + 1;
    let mut algorithm = first.clone();
    algorithm.algorithm += 1;
    let mut wrong_key = first.clone();
    wrong_key.key_id = second.key_id;
    let mut wrong_witness = r.key_reveal_witnesses[0].clone();
    wrong_witness.proof = r.key_reveal_witnesses[1].proof.clone();
    wrong_witness.reveal.pop_commitment =
        metis_protocol::key_reveal::key_reveal_pop_commitment(&wrong_witness.proof)?;
    let mut short_witness = r.key_reveal_witnesses[0].clone();
    short_witness.proof = short_witness.proof[..short_witness.proof.len() - 1]
        .to_vec()
        .try_into()?;
    short_witness.reveal.pop_commitment =
        metis_protocol::key_reveal::key_reveal_pop_commitment(&short_witness.proof)?;
    let mut input = input;
    let last_invalid = input.key_reveals.clone();
    let mut changed = ReplayRecord::from_ssz_bytes(&r.as_ssz_bytes()).unwrap();
    for (name, reveals, index, stage) in [
        (
            "repeated sequence",
            vec![first.clone(), first.clone()],
            1,
            KeyRevealFaultStage::Sequence,
        ),
        (
            "descending sequence",
            vec![second.clone(), first.clone()],
            1,
            KeyRevealFaultStage::Sequence,
        ),
        (
            "zero sequence",
            vec![zero],
            0,
            KeyRevealFaultStage::Sequence,
        ),
        (
            "unconsumed sequence",
            vec![unconsumed],
            0,
            KeyRevealFaultStage::Cursor,
        ),
        (
            "algorithm ineligible for the committed KeyID",
            vec![algorithm],
            0,
            KeyRevealFaultStage::Algorithm,
        ),
        (
            "KeyID mismatch",
            vec![wrong_key],
            0,
            KeyRevealFaultStage::KeyId,
        ),
        (
            "proof bound to another request",
            vec![wrong_witness.reveal.clone()],
            0,
            KeyRevealFaultStage::PoP,
        ),
        (
            "incorrect proof length",
            vec![short_witness.reveal.clone()],
            0,
            KeyRevealFaultStage::PoP,
        ),
    ] {
        changed.key_reveal_witnesses = match name {
            "descending sequence" => vec![r.key_reveal_witnesses[1].clone()],
            "proof bound to another request" => vec![wrong_witness.clone()],
            "incorrect proof length" => vec![short_witness.clone()],
            "repeated sequence" => vec![r.key_reveal_witnesses[0].clone()],
            _ => vec![],
        }
        .try_into()?;
        input.key_reveals = reveals.try_into()?;
        changed.original_input = input.as_ssz_bytes().try_into()?;
        changed.body.auction_mut().unwrap().evidence =
            DecisionEvidence::Fault(KeyRevealFaultLocator {
                index,
                stage: stage as u8,
            });
        assert_eq!(apply(&changed)?.root.0, r.header.consensus_root, "{name}");
    }

    // A fault cannot be converted to a normal result by clearing its locator.
    changed.key_reveal_witnesses = r.key_reveal_witnesses.clone();
    input.key_reveals = last_invalid;
    changed.header.kind = 1;
    changed.body.auction_mut().unwrap().predicate = 0;
    changed.body.auction_mut().unwrap().evidence = DecisionEvidence::None([]);
    changed.original_input = input.as_ssz_bytes().try_into()?;
    assert_eq!(
        apply(&changed).err().unwrap().to_string(),
        "invalid candidate key reveal at index 15 stage 7"
    );
    Ok(())
}

#[test]
fn request_histories() -> Result<()> {
    use anyhow::Context;
    let directory = std::env::var_os("METIS_REQUEST_HISTORY_DIR").map(Into::into);
    for (name, path) in history::cases(directory)? {
        let history = history::read(&path)?;
        let authority = authority_file(include_bytes!("../../../spec/genesis/authority.json"))?;
        let evidence: serde_json::Value =
            serde_json::from_str(include_str!("../../../spec/genesis/evidence.json"))?;
        let manifest: serde_json::Value =
            serde_json::from_str(include_str!("../../../spec/genesis/manifest.json"))?;
        let identity: replay::GenesisIdentity = serde_json::from_value(manifest.clone())?;
        let start = authenticate(authority.as_json(), &evidence)?;
        let mut head = genesis_head(&history["Genesis"], start.time)?;
        let execution_genesis = history["ExecutionGenesis"].as_u64().unwrap_or(0);
        head.e = execution_genesis;
        let name = name.as_str();
        let fee_lifecycle = name == "TestKeyRevealFeeLifecycle";
        let deferred_admission = name == "TestKeyRevealDAFeeBeforeAdmission";
        let maximum_fee_work = name == "TestMaximumKeyRevealFeeWork";
        let fee_repricing = name == "TestKeyRevealPricingAfterConsensusOnly";
        let escrow_coinbase = name == "TestKeyRevealEscrowCoinbase";
        let auto_cancel = name == "TestKeyRevealAutomaticCancellation";
        let all_fee_refunds = name == "TestAllKeyRevealFeeRefunds";
        let pending_capacity = name == "TestKeyRevealPendingCapacity";
        let expiry = name == "TestKeyRevealExpiry";
        let seeded = name == "TestSeededKeyRevealDifferential";
        let maximum_expiry = name == "TestMaximumKeyRevealExpiryWork";
        let cold = name == "cold";
        let mixed = name == "mixed" || name == "reentry";
        let (expiry_height, self_expiry) = match name {
            "expiry-self" => (8, true),
            "expiry-auction" => (8, false),
            "withdrawals-expiry-self" => (10, true),
            "withdrawals-expiry-auction" => (10, false),
            _ => (0, false),
        };
        let check_go_auth_roots = expiry_height != 0
            || name.starts_with("TestInvalidTransaction")
            || cold
            || mixed
            || name == "TestExecutionGovernance"
            || fee_lifecycle
            || deferred_admission
            || maximum_fee_work
            || fee_repricing
            || escrow_coinbase
            || auto_cancel
            || all_fee_refunds
            || pending_capacity
            || expiry
            || maximum_expiry
            || seeded;
        let plan = metis_protocol::Schedule::new(identity.protocol_version, head.time, vec![])?;
        let config: serde_json::Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/da/settlement-config.json"
        ))?;
        let schedule = metis_protocol::ReplaySchedule::from_witness(
            identity.instance,
            identity.protocol_version,
            serde_json::from_value(config["prefixes"][0]["scheduleCommitment"].clone())?,
            &plan,
        )?;
        let steps = history["Steps"].as_array().context("missing steps")?;
        let end = steps.len() as u64;
        let start_batch = || {
            replay::StateParent::from_witness_genesis(
                schedule,
                head.block_id.into(),
                head.clone(),
                identity,
                None,
                authority.clone(),
                &evidence,
            )?
            .batch(identity.protocol_version, end)
        };
        let mut unsigned = start_batch()?;
        let mut split = matches!(
            name,
            "TestHubBacklogAcrossConsensusOnlyResults"
                | "TestKeyRevealFeeLifecycle"
                | "TestInvalidKeyReveal"
                | "TestRecommittedBeneficiary"
                | "TestInvalidTransactionPrefix"
                | "TestInvalidTransactionFunding"
                | "TestInvalidTransactionSettlement"
                | "TestInvalidTransactionAncestor"
                | "TestInvalidTransactionReveal"
                | "TestInvalidTransactionFIFO"
        )
        .then(start_batch)
        .transpose()?;
        let mut suffix: Option<replay::StateReplay<'_>> = None;
        let mut facts = HistoryFacts::default();
        let mut range =
            replay::RangeReplay::from_genesis(head, identity, None, authority, &evidence)
                .with_context(|| format!("{} Genesis", path.display()))?;
        let key_reveal_history = name == "TestInvalidKeyReveal";
        for step in steps {
            let raw =
                |key: &str| -> Result<Bytes> { Ok(serde_json::from_value(step[key].clone())?) };
            let record = raw("Record")?;
            let r = ReplayRecord::from_ssz_bytes(&record).unwrap();
            let witness = raw("Witness")?;
            let recommitted = !step["FalseNormal"].is_null();
            if recommitted {
                use ssz::Encode;
                let parent = range.head().clone();
                let false_normal = raw("FalseNormal")?;
                let claimed = ReplayRecord::decode_canonical(&false_normal)?;
                let wrong = raw("WrongPayoutHeader")?;
                let wrong_header: alloy_consensus::Header = decode_exact(&wrong)?;
                let actual = raw("CandidateHeader")?;
                let actual_header: alloy_consensus::Header = decode_exact(&actual)?;
                assert_ne!(actual_header.beneficiary, wrong_header.beneficiary);
                assert_eq!(r.body.auction().unwrap().bid.sequencer_index, 0);
                assert_eq!(
                    claimed.body.auction().unwrap().bid.as_ssz_bytes(),
                    r.body.auction().unwrap().bid.as_ssz_bytes()
                );
                assert_eq!(claimed.signatures[0], r.signatures[0]);
                assert_eq!(
                    claimed.body.auction().unwrap().descriptor,
                    r.body.auction().unwrap().descriptor
                );
                assert_eq!(claimed.original_input, r.original_input);
                assert_eq!(claimed.header.kind, 1);
                assert_eq!(claimed.header.execution_hash, wrong_header.hash_slow().0);
                assert_eq!(
                    r.body.auction().unwrap().bid.execution_hash,
                    claimed.header.execution_hash
                );
                assert_eq!(
                    range
                        .advance(&false_normal, &witness, &wrong, &[], None)
                        .unwrap_err()
                        .to_string(),
                    "candidate header environment mismatch"
                );
                assert_eq!(range.head(), &parent);
                assert_eq!(
                    (r.header.kind, r.body.predicate()),
                    (3, metis_protocol::normal::INVALID_EXECUTION_HASH)
                );
                assert!(
                    unsigned
                        .advance(r.replay_inputs(), &witness, &[], &[], None)
                        .is_err()
                );
                assert_eq!(unsigned.head(), &parent);
            }
            let requests_for = |field: &str| -> Result<Vec<Bytes>> {
                Ok(
                    serde_json::from_value::<Option<Vec<Bytes>>>(step[field].clone())?
                        .unwrap_or_default(),
                )
            };
            let (header, requests) = match (r.header.kind, r.body.predicate()) {
                (1, _) => (raw("Header")?, requests_for("Requests")?),
                (3, INVALID_EXECUTION_HASH | INVALID_EXECUTION_BLOCK_SIZE) => (
                    raw("CandidateHeader")?,
                    serde_json::from_value(step["CandidateRequests"].clone())?,
                ),
                _ => (Bytes::new(), vec![]),
            };
            if key_reveal_history && r.header.height == 3 {
                assert_eq!(
                    r.body.predicate(),
                    metis_protocol::normal::INVALID_KEY_REVEAL
                );
                check_key_reveal_evidence(&mut range, &record, &r, &witness)?;
                let parent = range.head().clone();
                assert_eq!(
                    range
                        .advance(&raw("WrongKeyRevealFault")?, &witness, &[], &[], None)
                        .unwrap_err()
                        .to_string(),
                    "key reveal fault locator differs from the first objective fault"
                );
                assert_eq!(range.head(), &parent);
            }
            if name == "TestRejectedKeyRevealReplay" && r.header.height == 3 {
                assert_eq!(
                    (r.header.kind, r.body.predicate()),
                    (3, metis_protocol::normal::INVALID_KEY_REVEAL)
                );
                let input = Input::from_ssz_bytes(&r.original_input).unwrap();
                assert_eq!(input.key_reveals.len(), 1);
                check_key_reveal_openings(
                    &mut range,
                    &record,
                    r.header.network_instance_id,
                    input.key_reveals[0].sequence,
                    &witness,
                    false,
                )?;
            }
            if key_reveal_history && matches!(r.header.height, 2 | 4) {
                let parent = range.head().clone();
                let false_penalty = raw("FalseKeyRevealPenalty")?;
                let mut sections = rlp_list(&witness)?;
                let mut el = rlp_list(sections[3])?;
                el[1] = &[0xc0]; // Omit EL code, retaining the authenticated parent headers.
                el[2] = &[0xc0]; // Omit EL trie nodes.
                let parent_only = encode_raw_list(&el);
                sections[3] = &parent_only;
                assert_eq!(
                    range
                        .advance(&false_penalty, &encode_raw_list(&sections), &[], &[], None)
                        .unwrap_err()
                        .to_string(),
                    "key reveal penalty lacks an invalid reveal"
                );
                assert_eq!(range.head(), &parent);
            }
            if (name == "TestBlockHashWitness" && r.header.height == 4)
                || (name == "TestInvalidTransactionAncestor" && r.header.height == 3)
            {
                let mut sections = rlp_list(&witness)?;
                let mut el = rlp_list(sections[3])?;
                let headers = rlp_list(el[0])?;
                let missing_keys = encode_raw_list(&el[..3]);
                sections[3] = &missing_keys;
                assert_eq!(
                    range
                        .advance(
                            &record,
                            &encode_raw_list(&sections),
                            &header,
                            &requests,
                            None
                        )
                        .unwrap_err()
                        .to_string(),
                    "invalid geth execution witness"
                );
                let parent_only = encode_raw_list(&[headers.last().context("missing parent")?]);
                el[0] = &parent_only;
                let incomplete = encode_raw_list(&el);
                sections[3] = &incomplete;
                let error = range
                    .advance(
                        &record,
                        &encode_raw_list(&sections),
                        &header,
                        &requests,
                        None,
                    )
                    .unwrap_err();
                ensure!(
                    format!("{error:#}").contains("missing BLOCKHASH ancestor"),
                    "unexpected missing ancestry failure: {error:#}"
                );
            }
            if name == "TestInvalidTransactionPrefix" && r.header.height == 2 {
                let parent = range.head().clone();
                let bad = raw("FalseTransactionPenalty")?;
                let wrong = ReplayRecord::decode_canonical(&bad)?;
                assert_eq!(r.original_input, wrong.original_input);
                assert_eq!(r.signatures[0], wrong.signatures[0]);
                assert_eq!(wrong.body.predicate(), INVALID_TRANSACTION);
                let err = range.advance(&bad, &witness, &[], &[], None).unwrap_err();
                assert_eq!(err.to_string(), "no invalid transaction");
                let err = unsigned
                    .advance(wrong.replay_inputs(), &witness, &[], &[], None)
                    .unwrap_err();
                assert_eq!(err.to_string(), "no invalid transaction");
                assert_eq!(range.head(), &parent);
                assert_eq!(unsigned.head(), &parent);
            }
            if step.get("UnusedMemberWitness").is_some() {
                let parent = range.head().clone();
                let extra = raw("UnusedMemberWitness")?;
                let error = range.advance(&record, &extra, &[], &[], None).unwrap_err();
                assert_eq!(error.to_string(), "unused historical member rows");
                let error = unsigned
                    .advance(r.replay_inputs(), &extra, &[], &[], None)
                    .unwrap_err();
                assert_eq!(error.to_string(), "unused historical member rows");
                assert_eq!(range.head(), &parent);
                assert_eq!(unsigned.head(), &parent);
            }
            if let Some(required) = step.get("RequiredNode") {
                let parent = range.head().clone();
                let required: B256 = serde_json::from_value(required.clone())?;
                let mut sections = rlp_list(&witness)?;
                let mut el = rlp_list(sections[3])?;
                let nodes: Vec<Bytes> = decode_exact(el[2])?;
                let kept: Vec<_> = nodes
                    .iter()
                    .filter(|node| alloy_primitives::keccak256(node) != required)
                    .collect();
                assert_eq!(kept.len() + 1, nodes.len());
                let kept = encode(kept);
                el[2] = &kept;
                let incomplete = encode_raw_list(&el);
                sections[3] = &incomplete;
                let error = range
                    .advance(
                        &record,
                        &encode_raw_list(&sections),
                        &header,
                        &requests,
                        None,
                    )
                    .unwrap_err();
                assert!(
                    error.chain().any(|cause| matches!(
                        cause.downcast_ref::<eth_trie::TrieError>(),
                        Some(eth_trie::TrieError::MissingTrieNode { node_hash, .. }) if *node_hash == required
                    )),
                    "expected missing trie node {required}: {error:#}"
                );
                assert_eq!(range.head(), &parent);
            }
            if let Some(interval) = step.get("Interval") {
                use metis_execution_stf::{Interval, IntervalAnchor, execute};
                let interval: Interval = serde_json::from_value(interval.clone())?;
                let anchor = || IntervalAnchor {
                    pre_root: interval.public.environment.pre_root,
                    genesis_number: execution_genesis,
                    parent_hash: r.body.context.parent.execution_hash.into(),
                    protocol_version: r.body.context.protocol_version,
                    network_instance_id: r.body.context.network_instance_id.into(),
                    execution_time: r.body.context.execution_time,
                };
                let environment = &interval.public.environment;
                assert_eq!(
                    execute(anchor(), environment.clone(), interval.witness.clone())?,
                    interval.public
                );
                if interval.witness.headers.len() > 1 {
                    let mut incomplete = interval.witness.clone();
                    incomplete.headers.truncate(1);
                    let error = execute(anchor(), environment.clone(), incomplete).unwrap_err();
                    ensure!(
                        format!("{error:#}").contains("missing BLOCKHASH ancestor"),
                        "expected missing ancestor: {error:#}"
                    );
                }
                let mut early = anchor();
                early.execution_time -= 1;
                assert!(execute(early, environment.clone(), interval.witness.clone()).is_err());
                let mut version = anchor();
                version.protocol_version = metis_protocol::ProtocolVersion(2);
                assert!(execute(version, environment.clone(), interval.witness.clone()).is_err());
                let mut wrong = anchor();
                wrong.parent_hash = B256::ZERO;
                assert_eq!(
                    execute(wrong, environment.clone(), interval.witness)
                        .unwrap_err()
                        .to_string(),
                    "execution parent mismatch"
                );
            }
            if fee_lifecycle && r.header.height == 1 {
                use metis_protocol::{Hash, NetworkInstanceID, hub, native::NativeParent};
                let parent = NativeParent::open(
                    NetworkInstanceID(Hash(r.body.context.network_instance_id)),
                    Hash(r.body.context.parent.consensus_root),
                    &witness,
                )?;
                let mut prefix = hub::decode_prefix(&requests[0][1..])?;
                let mut overflow = r.replay_inputs();
                overflow.header.height = u64::MAX;
                // Preserve the same-block enqueue relation when moving this
                // admission to the height where its expiry would overflow.
                for request in &mut prefix {
                    assert_eq!(request.enqueuedHeight, r.header.height);
                    request.enqueuedHeight = overflow.header.height;
                }
                let hub_address = metis_protocol::addresses::L2_REQUEST_HUB;
                let effects = parent.apply(
                    &overflow,
                    None,
                    &prefix,
                    hub_address.into_array(),
                    None,
                    None,
                )?;
                assert_eq!(
                    effects
                        .key_reveal_fees
                        .into_iter()
                        .map(|fee| (fee.sequence, fee.action))
                        .collect::<Vec<_>>(),
                    [
                        (1, metis_protocol::native::KeyRevealFeeAction::Reject),
                        (2, metis_protocol::native::KeyRevealFeeAction::Reject)
                    ]
                );
            }
            if fee_lifecycle && r.header.height == 2 {
                check_pending_index_and_count_openings(
                    &mut range, &record, &r, &witness, &header, &requests,
                )?;
            }
            if (maximum_fee_work && r.header.height == 2) || all_fee_refunds {
                check_maximum_key_reveal_fee_outcomes(&r, &witness, &requests)?;
            }
            if deferred_admission {
                use metis_protocol::native::KeyRevealFeeAction::Reject;
                let fees: &[_] = if r.header.height == 1 {
                    &[]
                } else {
                    &[(17, Reject)]
                };
                check_key_reveal_fee_order(&r, &witness, &requests, fees)?;
            }
            if expiry && r.header.height == 4 {
                check_key_reveal_openings(
                    &mut range,
                    &record,
                    r.header.network_instance_id,
                    4,
                    &witness,
                    true,
                )?;
            }
            if r.header.height == expiry_height {
                let with_withdrawals = expiry_height == 10;
                use metis_protocol::native::KeyRevealFeeAction::{Admit, RefundTip, Reject};
                let action = if self_expiry { Reject } else { Admit };
                let offset = if with_withdrawals { 32 } else { 0 };
                let expected: Vec<_> = (1..=64)
                    .map(|seq| (offset + seq, RefundTip))
                    .chain((65..=80).map(|seq| (offset + seq, action)))
                    .collect();
                check_key_reveal_fee_order(&r, &witness, &requests, &expected)?;
                let effects = native_effects(&r, &witness, &requests)?;
                let deposits: Vec<_> = effects
                    .deposit_outcomes
                    .iter()
                    .map(|(request, accepted)| (request.sequence, *accepted))
                    .collect();
                let count = if self_expiry { 80 } else { 64 };
                assert_eq!(
                    deposits,
                    (1..=count)
                        .map(|seq| (offset + seq, false))
                        .collect::<Vec<_>>()
                );
                assert_eq!(effects.consumed, offset + 80);
                if with_withdrawals {
                    let first = if self_expiry { 3 } else { 4 };
                    assert_eq!(effects.withdrawals.len(), 16);
                    for (index, payment) in effects.withdrawals.iter().enumerate() {
                        assert_eq!(payment.index, index as u64);
                        assert_eq!(payment.validator_index, first + index as u64);
                        assert_eq!(payment.amount, 1);
                    }
                }
            }
            if expiry && r.header.height == 5 || maximum_expiry && r.header.height == 4 {
                use metis_protocol::native::KeyRevealFeeAction::{Admit, RefundTip, Settle};
                let expected: Vec<_> = if expiry {
                    vec![(4, RefundTip), (2, Settle), (6, Admit), (6, RefundTip)]
                } else {
                    (2..=17)
                        .map(|seq| (seq, RefundTip))
                        .chain((18..=33).map(|seq| (seq, Admit)))
                        .collect()
                };
                check_key_reveal_fee_order(&r, &witness, &requests, &expected)?;
            }
            if seeded && r.header.kind == 1 {
                let expected = &step["KeyRevealObservation"];
                let effects = native_effects(&r, &witness, &requests)?;
                let fees: Vec<_> = effects
                    .key_reveal_fees
                    .iter()
                    .map(|fee| [fee.sequence, fee.action as u64])
                    .collect();
                let deposits: Vec<_> = effects
                    .deposit_outcomes
                    .iter()
                    .map(|(request, accepted)| [request.sequence, u64::from(*accepted)])
                    .collect();
                assert_eq!(serde_json::to_value(fees)?, expected["Fees"]);
                assert_eq!(serde_json::to_value(deposits)?, expected["Deposits"]);
                assert_eq!(effects.root.0, r.header.consensus_root);
            }
            if name == "TestWeightedWinnerGovernance" && r.header.height == 6 {
                // The opening contains the 64 registered members and member 50
                // for its outstanding principal. No unrelated history is needed.
                let mut sections = rlp_list(&witness)?;
                let mut rows = rlp_list(sections[1])?;
                assert_eq!(rows.len(), 1 + 64 + 1);
                let index = |row: &[u8]| -> Result<u64> {
                    let bytes = decode_exact::<Bytes>(row)?;
                    Ok(decode_exact(rlp_list(&bytes)?[0])?)
                };
                assert_eq!(index(rows[51])?, 50);
                assert_eq!(index(rows[52])?, 52);
                let parent = range.head().clone();
                let bytes = decode_exact::<Bytes>(rows[51])?;
                let member = rlp_list(rlp_list(&bytes)?[1])?;
                let identity = rlp_list(member[2])?;
                let key = decode_exact::<B256>(rlp_list(identity[0])?[1])?;
                for (ns, key, reason) in [
                    (
                        4,
                        &50u64.to_le_bytes()[..],
                        "member row differs from native preimage",
                    ),
                    (31, key.as_slice(), "native preimage commitment mismatch"),
                ] {
                    let bad =
                        changed_opening(&witness, r.header.network_instance_id, ns, key, false)?
                            .context("missing historical preimage")?;
                    let err = range
                        .advance(&record, &bad, &header, &requests, None)
                        .unwrap_err();
                    assert_eq!(err.to_string(), reason);
                    assert_eq!(range.head(), &parent);
                }
                rows.remove(51);
                let pruned = encode_raw_list(&rows);
                sections[1] = &pruned;
                let bad = encode_raw_list(&sections);
                let err = range
                    .advance(&record, &bad, &header, &requests, None)
                    .unwrap_err();
                assert_eq!(err.to_string(), "missing historical member row");
                assert_eq!(range.head(), &parent);
            }
            if name == "TestCreationMinBond" {
                use metis_protocol::native::KeyRevealFeeAction::{Admit, Reject, Settle};
                let effects = native_effects(&r, &witness, &requests)?;
                let deposits = effects
                    .deposit_outcomes
                    .iter()
                    .map(|(r, ok)| (r.sequence, *ok))
                    .collect::<Vec<_>>();
                let fees = effects
                    .key_reveal_fees
                    .iter()
                    .map(|f| (f.sequence, f.action))
                    .collect::<Vec<_>>();
                match r.header.height {
                    1 => {
                        assert_eq!(deposits, [(1, false)]);
                        assert_eq!(fees, [(1, Reject), (2, Admit), (3, Admit), (4, Admit)]);
                    }
                    2 => {
                        assert_eq!(deposits, [(2, true), (3, true)]);
                        assert_eq!(fees, [(2, Settle), (3, Settle)]);
                        assert_eq!(effects.identities.len(), 2);
                    }
                    3 => {
                        assert_eq!(deposits, [(4, false)]);
                        assert_eq!(fees, [(4, Settle)]);
                        assert!(effects.identities.is_empty());
                    }
                    _ => unreachable!(),
                }
            }
            if name == "TestIdentityUpdateLimit" && r.header.height == 5 {
                let effects = native_effects(&r, &witness, &requests)?;
                assert_eq!(effects.withdrawals.len(), 16);
                assert_eq!(effects.identities.len(), 48);
                for (update, index) in effects.identities.iter().zip((2..34).chain(64..80)) {
                    assert_eq!(update.index, index);
                    assert_eq!(update.owner == [0; 20], index < 18);
                    assert_eq!(update.nominee != [0; 20], (18..34).contains(&index));
                    assert!(!update.exiting);
                }
            }
            let started = std::time::Instant::now();
            let signed = range
                .advance(&record, &witness, &header, &requests, None)
                .with_context(|| format!("{} H{}", path.display(), r.header.height))?;
            let elapsed = started.elapsed();
            if matches!(
                (name, r.header.height),
                ("TestMaximumRecoveryNormal" | "TestEmptyRegistration", 1)
                    | (
                        "TestFullBlockSystemWork" | "TestWeightedWinnerGovernance",
                        6
                    )
                    | ("TestIdentityUpdateLimit", 5)
            ) {
                let sections = metis_protocol::normal::WitnessSections::decode(&witness)?;
                let frontier = sections.native_frontier;
                let leaves = rlp_list(rlp_list(frontier)?[0])?.len();
                let members = rlp_list(sections.native_table)?.len() - 1;
                eprintln!(
                    "{} H{} signed replay {elapsed:?}, Witness {} B, {} members, Frontier {} B, {} leaves",
                    name,
                    r.header.height,
                    witness.len(),
                    members,
                    frontier.len(),
                    leaves
                );
            }
            if name == "TestEndBlockRaisedBid" {
                let effects = native_effects(&r, &witness, &requests)?;
                // H1 commits the raised bid. The competing withdrawal would
                // fit at 10 Gwei, but not at 12. H2 is a real zero-price win.
                let zero_price = r.header.height == 2;
                let bid = if zero_price { 0 } else { 12 };
                assert_eq!(r.body.auction().unwrap().bid.amount, bid);
                assert_eq!(
                    (effects.rewards.fixed_gwei, effects.rewards.bid_gwei),
                    (1, bid)
                );
                assert!(effects.withdrawals.is_empty());
                if zero_price {
                    assert!(signed.as_ref().unwrap().results.is_empty());
                    assert!(requests.is_empty());
                    assert!(
                        effects.deposit_outcomes.is_empty() && effects.key_reveal_fees.is_empty()
                    );
                }
            }
            if name == "TestEndBlockBeneficiaryChange" {
                let effects = native_effects(&r, &witness, &requests)?;
                let original: alloy_primitives::Address =
                    serde_json::from_value(manifest["Sequencers"][0]["Beneficiary"].clone())?;
                // H1 and H6 update the payout. Both still pay the old
                // beneficiary, including the block with the ownership change.
                let recipient = if (2..=6).contains(&r.header.height) {
                    alloy_primitives::address!("00000000000000000000000000000000000000ac")
                } else {
                    original
                };
                assert_eq!(effects.rewards.coinbase, recipient.into_array());
                assert_eq!(
                    (effects.rewards.fixed_gwei, effects.rewards.bid_gwei),
                    (1, 1)
                );
            }
            if name == "TestWeightedWinnerGovernance" && r.header.height == 7 {
                let effects = native_effects(&r, &witness, &requests)?;
                assert_eq!(
                    (effects.rewards.fixed_gwei, effects.rewards.bid_gwei),
                    (1, 90)
                );
                assert_ne!(effects.rewards.coinbase, effects.rewards.validator);
                let input = Input::from_ssz_bytes(&r.original_input).unwrap();
                let transactions = input
                    .transactions
                    .iter()
                    .map(|t| Bytes::copy_from_slice(t))
                    .collect::<Vec<_>>();
                let da_price = signed
                    .as_ref()
                    .context("missing weighted execution")?
                    .environment
                    .da_price;
                let check = |rewards| {
                    normal::execute(
                        normal::Context {
                            schedule,
                            outbox_domain: None,
                            parent_hash: r.body.context.parent.execution_hash.into(),
                            execution_hash: r.header.execution_hash.into(),
                            chain_id: 761001,
                            execution_genesis: 0,
                            da_price,
                            penalty_gwei: 0,
                            projection: None,
                            origin_storage_root: None,
                            consumed: effects.consumed,
                            rewards,
                            identities: &effects.identities,
                            withdrawals: &effects.withdrawals,
                            deposit_outcomes: &effects.deposit_outcomes,
                            key_reveal_fees: &effects.key_reveal_fees,
                            key_reveal_bytes: &[],
                        },
                        &header,
                        &transactions,
                        &witness,
                    )
                };
                assert_eq!(&check(effects.rewards)?, signed.as_ref().unwrap());
                let mut swapped = effects.rewards;
                std::mem::swap(&mut swapped.fixed_gwei, &mut swapped.bid_gwei);
                let mut redirected = effects.rewards;
                redirected.validator = redirected.coinbase;
                for forged in [swapped, redirected] {
                    assert_eq!(
                        check(forged).unwrap_err().to_string(),
                        "execution root mismatch"
                    );
                }
            }
            if recommitted {
                let head = range.head();
                let parent = &r.body.context.parent;
                assert!(signed.is_none());
                assert_eq!(head.h, parent.h + 1);
                assert_eq!(head.e, parent.e);
                assert_eq!(head.execution_hash, parent.execution_hash);
                assert_eq!(head.execution_root, parent.execution_root);
            }
            let replay::UnsignedResult {
                block: result,
                auth_roots: roots,
                transaction_failure,
                ..
            } = unsigned.advance(r.replay_inputs(), &witness, &header, &requests, None)?;
            assert_eq!(result, signed);
            assert_eq!(unsigned.head(), range.head());
            let expected_fault = match (name, r.header.height) {
                (
                    "TestInvalidTransactionA"
                    | "TestInvalidTransactionB"
                    | "TestInvalidTransactionC",
                    1,
                )
                | ("TestInvalidTransactionSettlement", 1 | 2)
                | ("TestInvalidTransactionFIFO", 5 | 7)
                | ("TestInvalidTransactionReveal", 2) => Some((0, "nonce")),
                ("TestInvalidTransactionD", 1) => Some((0, "fee width")),
                ("TestInvalidTransactionPrefix", 1) | ("TestInvalidTransactionAncestor", 3) => {
                    Some((2, "nonce"))
                }
                ("TestInvalidTransactionFunding", 1) => Some((3, "DA balance")),
                _ => None,
            };
            assert_eq!(
                transaction_failure.map(|f| (f.index, f.reason)),
                expected_fault,
                "{name}"
            );
            assert_eq!(
                r.body.predicate() == INVALID_TRANSACTION,
                expected_fault.is_some()
            );
            if expected_fault.is_some() {
                let parent = &r.body.context.parent;
                assert!(signed.is_none());
                assert_eq!(range.head().e, parent.e);
                assert_eq!(range.head().execution_hash, parent.execution_hash);
                assert_eq!(range.head().execution_root, parent.execution_root);
            }
            if let Some(cursor) = &mut split {
                // A new Batch after H1 and a resumed shard have different fold
                // domains, but must yield the same results and obligations.
                for replay in std::iter::once(&mut *cursor).chain(suffix.iter_mut()) {
                    let step =
                        replay.advance(r.replay_inputs(), &witness, &header, &requests, None)?;
                    assert_eq!(&step.head, range.head());
                    assert_eq!(step.block, signed);
                    assert_eq!(step.auth_roots, roots);
                }
                let shard = cursor.seal_shard()?;
                facts.extend(shard.facts.iter())?;
                let parent = range.parent_state()?;
                assert_eq!(shard.post, parent);
                if r.header.height < end {
                    // Header always describes the installed E, including after
                    // NO_REVEAL and INVALID. These fixtures keep Genesis L1.
                    let reopen = || {
                        let opening = replay::ParentOpening {
                            consensus: r.header.clone(),
                            execution: decode_exact(&raw("Header")?)?,
                            published: authenticate(parent.authority.as_json(), &evidence)?,
                        };
                        replay::StateParent::from_approved(schedule, parent.clone(), opening)
                    };
                    if r.header.height == 1 {
                        suffix = Some(reopen()?.batch(identity.protocol_version, end)?);
                    }
                    *cursor = reopen()?.resume(&shard)?;
                } else {
                    let all = unsigned.seal_shard()?;
                    assert_eq!(all.post, parent);
                    assert_eq!(all.cumulative, shard.cumulative);
                    assert!(facts.iter().eq(all.facts.iter()));
                    assert!(facts.iter().eq(range.take_history_facts().iter()));
                    let mut tail = suffix.take().context("missing nonzero parent")?;
                    assert_eq!(tail.seal_shard()?.post, parent);
                    tail.finish_batch()?;
                }
            }
            if check_go_auth_roots {
                let expected = match r.header.height {
                    h if name == "TestInvalidTransactionReveal" => [2, 3, 4][h as usize - 1],
                    h if name == "TestInvalidTransactionSettlement" => [2, 2, 1, 1][h as usize - 1],
                    h if cold => [1, 1, 1, 2, 2][h as usize - 1],
                    h if mixed => [2, 1, 1, 2, 2][h as usize - 1],
                    h if self_expiry && h == expiry_height => 1,
                    2 if maximum_fee_work => 18,
                    2 if fee_lifecycle => 3,
                    3 if escrow_coinbase => 3,
                    6 if pending_capacity => 3,
                    5 if expiry => 3,
                    3 if seeded => 4,
                    7 if seeded => 3,
                    _ => 2,
                };
                assert_eq!(roots.len(), expected);
                let go_roots: Vec<B256> =
                    serde_json::from_value(step["AuthStatementRoots"].clone())?;
                assert_eq!(
                    roots,
                    go_roots.into_iter().map(|root| root.0).collect::<Vec<_>>()
                );
            }
            if fee_repricing && r.header.height == 3 {
                let result = signed.as_ref().context("missing repriced NORMAL result")?;
                assert_eq!(result.environment.da_price, 41);
                assert_eq!(
                    result.results.iter().map(|r| r.success).collect::<Vec<_>>(),
                    [true, false, true]
                );
            }
            if deferred_admission {
                let result = signed
                    .as_ref()
                    .context("missing deferred-admission NORMAL")?;
                if r.header.height == 1 {
                    assert_eq!(result.results.len(), 19);
                    assert!(result.results[..17].iter().all(|receipt| receipt.success));
                    assert!(!result.results[17].success);
                    assert!(result.results[18].success);
                } else {
                    assert!(result.results.is_empty());
                }
            }
            if escrow_coinbase && r.header.height == 4 {
                let result = signed
                    .as_ref()
                    .context("missing post-settlement refund attempt")?;
                assert_eq!(result.results.len(), 1);
                assert!(!result.results[0].success);
            }
            if expiry && r.header.height == 6 {
                let result = signed.as_ref().context("missing expiration refunds")?;
                assert_eq!(result.results.len(), 9);
                assert!(result.results.iter().all(|r| r.success));
            }
            if auto_cancel && r.header.height == 6 {
                let result = signed.as_ref().context("missing cancellation refunds")?;
                assert_eq!(
                    result.results.iter().map(|r| r.success).collect::<Vec<_>>(),
                    [true, true, false, false]
                );
            }
        }
    }
    Ok(())
}

fn check_key_reveal_fee_order(
    r: &ReplayRecord,
    witness: &[u8],
    requests: &[Bytes],
    expected: &[(u64, metis_protocol::native::KeyRevealFeeAction)],
) -> Result<()> {
    let effects = native_effects(r, witness, requests)?;
    let actual: Vec<_> = effects
        .key_reveal_fees
        .into_iter()
        .map(|item| (item.sequence, item.action))
        .collect();
    assert_eq!(actual, expected);
    assert_eq!(effects.root.0, r.header.consensus_root);
    Ok(())
}

fn native_effects(
    r: &ReplayRecord,
    witness: &[u8],
    requests: &[Bytes],
) -> Result<metis_protocol::native::Effects> {
    use metis_protocol::{Hash, NetworkInstanceID, hub, native::NativeParent};
    let hub = metis_protocol::addresses::L2_REQUEST_HUB;
    let parent = NativeParent::open(
        NetworkInstanceID(Hash(r.body.context.network_instance_id)),
        Hash(r.body.context.parent.consensus_root),
        witness,
    )?;
    let prefix = requests
        .iter()
        .find(|request| request[0] == hub::REQUEST_TYPE)
        .map(|request| hub::decode_prefix(&request[1..]))
        .transpose()?
        .unwrap_or_default();
    parent.apply(
        &r.replay_inputs(),
        Some(&r.key_reveal_witnesses),
        &prefix,
        hub.into_array(),
        None,
        None,
    )
}

fn check_maximum_key_reveal_fee_outcomes(
    r: &ReplayRecord,
    witness: &[u8],
    requests: &[Bytes],
) -> Result<()> {
    use metis_protocol::{hub, native::KeyRevealFeeAction};
    let settled = if r.header.height == 2 {
        assert_eq!(requests.len(), 2);
        assert_eq!(requests[1][0], hub::KEY_REVEAL_TYPE);
        16
    } else {
        assert_eq!(requests.len(), 1);
        0
    };
    assert_eq!(requests[0][0], hub::REQUEST_TYPE);
    let expected: Vec<_> = (1..=settled + 16)
        .map(|sequence| {
            let action = if sequence <= settled {
                KeyRevealFeeAction::Settle
            } else {
                KeyRevealFeeAction::Reject
            };
            (sequence, action)
        })
        .collect();
    check_key_reveal_fee_order(r, witness, requests, &expected)
}

fn check_pending_index_and_count_openings(
    range: &mut replay::RangeReplay,
    record: &[u8],
    r: &ReplayRecord,
    witness: &[u8],
    header: &[u8],
    requests: &[Bytes],
) -> Result<()> {
    use anyhow::Context;
    let parent = range.head().clone();
    let sections = rlp_list(witness)?;
    let frontier = rlp_list(sections[2])?;
    let leaves = rlp_list(frontier[0])?;
    let mut domain = [0; 32];
    domain[..b"METIS_STATE_KEY".len()].copy_from_slice(b"METIS_STATE_KEY");
    for (namespace, key) in [
        (25u16, &0u64.to_le_bytes()[..]),
        (26, &[]),
        (27, &[]),
        (28, &[]),
    ] {
        let path = alloy_primitives::keccak256(
            [
                domain.as_slice(),
                &r.header.network_instance_id,
                &namespace.to_le_bytes(),
                key,
            ]
            .concat(),
        );
        let (index, row) = leaves
            .iter()
            .enumerate()
            .find_map(|(i, leaf)| {
                let row = rlp_list(leaf).ok()?;
                (decode_exact::<B256>(row[0]).ok()? == path).then_some((i, row))
            })
            .with_context(|| format!("missing expected namespace {namespace} witness path"))?;
        let mut corrupted = decode_exact::<Bytes>(row[2])?.to_vec();
        assert_eq!(corrupted.len(), if namespace == 28 { 512 } else { 8 });
        corrupted[0] ^= 1;
        for (data, expected) in [
            (&[][..], "invalid native ledger SSZ"),
            (&corrupted, "native preimage commitment mismatch"),
        ] {
            let mut row = row.clone();
            let encoded = encode(data);
            row[2] = &encoded;
            let row = encode_raw_list(&row);
            let mut leaves = leaves.clone();
            leaves[index] = &row;
            let leaves = encode_raw_list(&leaves);
            let mut frontier = frontier.clone();
            frontier[0] = &leaves;
            let frontier = encode_raw_list(&frontier);
            let mut sections = sections.clone();
            sections[2] = &frontier;
            let invalid = encode_raw_list(&sections);
            let err = range
                .advance(record, &invalid, header, requests, None)
                .unwrap_err();
            assert_eq!(err.to_string(), expected, "namespace {namespace}");
            assert_eq!(range.head(), &parent);
        }
    }
    Ok(())
}

// The published root commits the Genesis hash, not the full fork config.
// Reopening must check the active parameters even for an INHERIT-only Batch.
fn check_cold_authority(
    schedule: metis_protocol::ReplaySchedule<'_>,
    shard: &replay::StateShard,
    opening: impl Fn() -> Result<replay::ParentOpening>,
) -> Result<()> {
    // An approved parent holds a parsed Authority, so a schedule is refused
    // either when it is parsed or when the parent is reopened with it.
    let load = |network: &serde_json::Value| {
        let mut post = shard.post.clone();
        post.authority = Authority::parse(network)?;
        replay::StateParent::from_approved(schedule, post, opening()?)
    };
    let reject = |network: &serde_json::Value, reason: &str| -> Result<()> {
        let err = load(network)
            .err()
            .context("accepted unusable Ethereum schedule")?;
        assert!(err.to_string().contains(reason), "{err}");
        Ok(())
    };
    let network = shard.post.authority.as_json();
    let mut missing = network.clone();
    missing["chain"]["blobSchedule"]["cancun"] = serde_json::Value::Null;
    reject(&missing, r#"missing entry for fork "cancun""#)?;

    let mut inactive = network.clone();
    let chain = inactive["chain"].as_object_mut().unwrap();
    chain.remove("cancunTime").unwrap();
    chain.remove("pragueTime").unwrap();
    reject(&inactive, "missing historical blob schedule")?;

    let mut disabled = network.clone();
    disabled["chain"]["blobSchedule"]["prague"]["max"] = 0.into();
    reject(&disabled, "missing historical blob schedule")?;

    // A later fork can restore Blob support only at the published L1 time.
    let published = opening()?.published.time;
    assert!(published < shard.post.head.time);
    let chain = &mut disabled["chain"];
    chain["blobSchedule"]["bpo3"] = chain["blobSchedule"]["cancun"].clone();
    chain["bpo3Time"] = (published + 1).into();
    reject(&disabled, "missing historical blob schedule")?;
    disabled["chain"]["bpo3Time"] = published.into();
    load(&disabled)?;

    // Even a valid change to an unused parameter must disconnect the shard.
    let mut different = network.clone();
    different["chain"]["blobSchedule"]["cancun"]["target"] = 4.into();
    let err = load(&different)?
        .resume(shard)
        .err()
        .context("changed network accepted")?;
    assert_eq!(err.to_string(), "disconnected State shard");
    Ok(())
}

// Re-sign both objects after substituting one H1 role. Signature has no
// parent role registry, so this input must finish its journal before State.
fn signed_h1_with_unassigned_key(
    record: &ReplayRecord,
    schedule: metis_protocol::ReplaySchedule<'_>,
    mut journal: metis_protocol::signature_batch::SignaturePublicValues,
    role: usize,
) -> Result<metis_protocol::normal::ReplayInputs> {
    use metis_protocol::signature_batch::{
        SignatureBatchVerifier, append_auth_height, initial_auth_list_commitment,
    };
    use ml_dsa::{Keypair, MlDsa65, Signer, SigningKey};
    use tree_hash::TreeHash;

    // The development H1 uses seeds 2 and 1 for Bid and Result respectively.
    let mut seeds = [2, 1];
    seeds[role] = 99;
    let signers = seeds.map(|n| {
        let mut seed = ml_dsa::Seed::default();
        seed[31] = n;
        SigningKey::<MlDsa65>::from_seed(&seed)
    });
    let mut keys = record.signer_keys.clone();
    keys[role]
        .public_key
        .copy_from_slice(&signers[role].verifying_key().encode());
    let mut input = record.replay_inputs();
    let network = journal.network_instance_id.0;
    input.body.auction_mut().unwrap().bid.sequencer_key_id = keys[0].id(network);
    input.body.context.validator_key_id = keys[1].id(network);
    let open =
        metis_protocol::normal::ScheduledOpen::new(schedule, input.body.context.execution_time)?;
    let revised = input.reconstruct(open)?;
    let input = revised.inputs();
    let auction = input.body.auction().unwrap();
    assert_eq!(auction.selection.winning_bid, auction.bid.id());
    assert_eq!(auction.selection.auction_id, auction.bid.auction_id);
    let sign = |key: &SigningKey<MlDsa65>, root: B256, tag: &[u8]| {
        let digest =
            alloy_primitives::keccak256([root.0, B256::right_padding_from(tag).0].concat());
        key.sign(digest.as_slice()).encode()
    };
    let bid_sig = sign(&signers[0], auction.bid.tree_hash_root(), b"METIS_BID_SIGN");
    let result_sig = sign(
        &signers[1],
        input.header.tree_hash_root(),
        b"METIS_BLOCK_SIGN",
    );
    journal.end_height = 1;
    journal.last_block_id = revised.block_id().into();
    let initial = initial_auth_list_commitment(
        journal.network_instance_id,
        journal.protocol_version,
        1,
        1,
        journal.parent_block_id,
    );
    journal.auth_list_commitment = append_auth_height(initial, 1, &revised.auth_roots())?;
    let mut signatures =
        SignatureBatchVerifier::new(journal, metis_protocol::SignatureProofVersion::V1, schedule)?;
    signatures.push(
        input,
        &[&keys[0], &keys[1]],
        &[&bid_sig, &result_sig],
        &record.key_reveal_witnesses,
    )?;
    assert_eq!(signatures.finish()?, journal);
    Ok(revised.into_inputs())
}

#[test]
fn unsigned_state_replays_and_binds_historical_roles() -> Result<()> {
    use metis_protocol::{
        normal::ReplayInputs,
        signature_batch::{
            SignaturePublicValues, append_auth_height, initial_auth_list_commitment,
        },
    };
    use ssz::Encode;
    let history = history::read(Path::new(
        "../../spec/testvectors/requests/TestMaximumRecoveryRecords.json",
    ))?;
    let fixture: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/signature-public-values.json"
    ))?;
    let journal = SignaturePublicValues::decode(&alloy_primitives::hex::decode(
        fixture["journal"].as_str().unwrap(),
    )?)?;
    // Use the actual Go export for both Genesis replay and cold shard reopening.
    let authority = Authority::parse(&decode_authority(include_bytes!(
        "../../../spec/testvectors/l1-authority/development.json"
    ))?)?;
    let evidence = serde_json::from_str(include_str!("../../../spec/genesis/evidence.json"))?;
    let initial = authenticate(authority.as_json(), &evidence)?;
    let identity: replay::GenesisIdentity =
        serde_json::from_str(include_str!("../../../spec/genesis/manifest.json"))?;
    let state: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/state-shards.json"
    ))?;
    let plan = metis_protocol::Schedule::new(identity.protocol_version, initial.time, vec![])?;
    let schedule = metis_protocol::ReplaySchedule::from_witness(
        journal.network_instance_id,
        journal.protocol_version,
        serde_json::from_value(state["schedule"].clone())?,
        &plan,
    )?;
    let start_with = |expected, source| {
        replay::StateParent::from_witness_genesis(
            schedule,
            expected,
            genesis_head(&history["Genesis"], initial.time)?,
            identity,
            None,
            source,
            &evidence,
        )
    };
    let start = |expected| start_with(expected, authority.clone());
    let mut wrong_parent = journal.parent_block_id;
    wrong_parent[0] ^= 1;
    assert!(start(wrong_parent).is_err());
    let mut range =
        start(journal.parent_block_id)?.batch(journal.protocol_version, journal.end_height)?;
    let mut uninterrupted =
        start(journal.parent_block_id)?.batch(journal.protocol_version, journal.end_height)?;
    let mut union = HistoryFacts::default();
    let mut from_middle: Option<replay::StateReplay<'_>> = None;
    assert!(range.seal_shard().is_err());
    assert!(
        start(journal.parent_block_id)?
            .batch(journal.protocol_version, 0)
            .is_err()
    );
    assert!(
        start(journal.parent_block_id)?
            .batch(journal.protocol_version, journal.end_height)?
            .finish_batch()
            .is_err()
    );
    let mut auth = initial_auth_list_commitment(
        journal.network_instance_id,
        journal.protocol_version,
        journal.start_height,
        journal.end_height,
        journal.parent_block_id,
    );
    let steps = history["Steps"].as_array().unwrap();
    for (i, step) in steps.iter().enumerate() {
        let read =
            |field: &str| -> Result<Bytes> { Ok(serde_json::from_value(step[field].clone())?) };
        let r = ReplayRecord::decode_canonical(&read("Record")?)?;
        let witness = read("Witness")?;
        let header = if r.header.kind == 1 {
            read("Header")?
        } else {
            Bytes::new()
        };
        let requests = serde_json::from_value::<Option<Vec<Bytes>>>(step["Requests"].clone())?
            .unwrap_or_default();
        if i == 0 {
            let h1 = || start(journal.parent_block_id)?.batch(journal.protocol_version, 1);
            let mut clean = h1()?;
            clean.advance(r.replay_inputs(), &witness, &header, &requests, None)?;
            let control = clean.seal_shard()?;
            for (role, reason) in [
                (0, "bid KeyID differs from parent binding"),
                (1, "validator KeyID differs from parent binding"),
            ] {
                let input = signed_h1_with_unassigned_key(&r, schedule, journal, role)?;
                let mut state = h1()?;
                let parent = state.head().clone();
                let err = state
                    .advance(input, &witness, &header, &requests, None)
                    .unwrap_err();
                assert_eq!(err.to_string(), reason);
                assert_eq!(state.head(), &parent);
                assert!(state.seal_shard().is_err());
                state.advance(r.replay_inputs(), &witness, &header, &requests, None)?;
                let retry = state.seal_shard()?;
                assert_eq!(retry.cumulative, control.cumulative);
                assert_eq!(retry.post, control.post);
                assert_eq!(retry.facts, control.facts);
                state.finish_batch()?;
            }
            let mut wrong = r.replay_inputs();
            wrong.body.auction_mut().unwrap().bid.sequencer_key_id[0] ^= 1;
            wrong.header.body_root = wrong.body.root();
            let parent = range.head().clone();
            assert_eq!(
                range
                    .advance(wrong, &witness, &header, &requests, None)
                    .unwrap_err()
                    .to_string(),
                "bid KeyID differs from parent binding"
            );
            assert_eq!(range.head(), &parent);
        }
        if r.header.kind == 2 {
            let parent = range.head().clone();
            let mut too_early = r.replay_inputs();
            too_early.header.time = r.body.auction().unwrap().decision_window_start
                + r.body.auction().unwrap().reveal_window
                - 1;
            assert_eq!(
                range
                    .advance(too_early, &witness, &header, &requests, None)
                    .unwrap_err()
                    .to_string(),
                "result before authorized window"
            );
            let mut illegal_window = r.replay_inputs();
            illegal_window
                .body
                .auction_mut()
                .unwrap()
                .decision_window_start = r.body.auction().unwrap().selection.reveal_deadline + 1;
            illegal_window.header.body_root = illegal_window.body.root();
            assert_eq!(
                range
                    .advance(illegal_window, &witness, &header, &requests, None)
                    .unwrap_err()
                    .to_string(),
                "invalid recovery window"
            );
            assert_eq!(range.head(), &parent);
        }
        let input = ReplayInputs::from_ssz_bytes(&r.replay_inputs().as_ssz_bytes()).unwrap();
        let out = range.advance(input, &witness, &header, &requests, None)?;
        let full = uninterrupted.advance(r.replay_inputs(), &witness, &header, &requests, None)?;
        assert_eq!(out.block, full.block);
        assert_eq!(out.head, full.head);
        assert_eq!(out.auth_roots, full.auth_roots);
        let roots = out.auth_roots;
        if let Some(mid) = &mut from_middle {
            let cold = mid.advance(r.replay_inputs(), &witness, &header, &requests, None)?;
            assert_eq!(cold.head, full.head);
            assert_eq!(cold.block, full.block);
            assert_eq!(cold.auth_roots, full.auth_roots);
        }
        if i == 0 {
            let mut shard = range.seal_shard()?;
            union.extend(shard.facts.iter())?;
            let opening = || -> Result<replay::ParentOpening> {
                Ok(replay::ParentOpening {
                    consensus: r.header.clone(),
                    execution: decode_exact(&header)?,
                    published: authenticate(authority.as_json(), &evidence)?,
                })
            };
            let reopen =
                || replay::StateParent::from_approved(schedule, shard.post.clone(), opening()?);
            let mut bad = opening()?;
            bad.consensus.time += 1;
            assert!(replay::StateParent::from_approved(schedule, shard.post.clone(), bad).is_err());
            let mut bad = opening()?;
            bad.execution.number += 1;
            assert!(replay::StateParent::from_approved(schedule, shard.post.clone(), bad).is_err());
            let mut bad = shard.post.clone();
            bad.published[0] ^= 1;
            assert!(replay::StateParent::from_approved(schedule, bad, opening()?).is_err());
            check_cold_authority(schedule, &shard, opening)?;

            // Seal H1 independently from both file formats. Reopen each
            // output with the other file, then carry the export through H6.
            let network = Authority::parse(&decode_authority(include_bytes!(
                "../../../spec/genesis/authority.json"
            ))?)?;
            let mut file = start_with(journal.parent_block_id, network.clone())?
                .batch(journal.protocol_version, journal.end_height)?;
            file.advance(r.replay_inputs(), &witness, &header, &requests, None)?;
            let file = file.seal_shard()?;
            assert_eq!(shard.cumulative, file.cumulative);
            assert_eq!(shard.facts, file.facts);
            assert_eq!(shard.post, file.post);
            let mut from_file = file.post.clone();
            from_file.authority = network;
            replay::StateParent::from_approved(schedule, from_file, opening()?)?.resume(&shard)?;
            let mut from_export = shard.post.clone();
            from_export.authority = authority.clone();
            range = replay::StateParent::from_approved(schedule, from_export, opening()?)?
                .resume(&file)?;

            let mut bad = shard.post.clone();
            bad.applied = other_applied(bad.applied);
            assert!(
                replay::StateParent::from_approved(schedule, bad, opening()?)?
                    .resume(&shard)
                    .is_err()
            );
            shard.batch.schedule_commitment[0] ^= 1;
            assert!(reopen()?.resume(&shard).is_err());
            shard.batch.schedule_commitment[0] ^= 1;
            reopen()?.resume(&shard)?;
            from_middle = Some(reopen()?.batch(journal.protocol_version, journal.end_height)?);
            assert!(
                range
                    .advance(r.replay_inputs(), &witness, &header, &requests, None)
                    .is_err()
            );
        }
        let expected: Vec<B256> = serde_json::from_value(step["AuthStatementRoots"].clone())?;
        assert!(roots.iter().copied().map(B256::from).eq(expected));
        if let Some(next) = steps.get(i + 1) {
            let next: Bytes = serde_json::from_value(next["Record"].clone())?;
            assert_eq!(
                range.head(),
                &ReplayRecord::decode_canonical(&next)?
                    .replay
                    .body
                    .context
                    .parent
            );
        }
        auth = append_auth_height(auth, r.header.height, &roots)?;
    }
    assert_eq!(range.head().h, journal.end_height);
    assert_eq!(B256::from(range.head().block_id), journal.last_block_id);
    assert_eq!(auth, journal.auth_list_commitment);
    let last = range.seal_shard()?;
    let full = uninterrupted.seal_shard()?;
    let cold = from_middle.context("no cold range")?.seal_shard()?;
    union.extend(last.facts.iter())?;
    assert_eq!(union, full.facts);
    assert_eq!(last.facts, cold.facts);
    assert_eq!(last.post, full.post);
    assert_eq!(last.post, cold.post);
    assert_eq!(last.batch, full.batch);
    assert_eq!(last.cumulative, full.cumulative);
    assert_ne!(last.initial, cold.initial);
    assert_eq!(last.cumulative.auth, journal.auth_list_commitment);
    assert_eq!(
        last.cumulative.replay,
        serde_json::from_value::<B256>(state["replayCommitment"].clone())?
    );
    range.finish_batch()?;
    Ok(())
}

struct PublishedRange {
    public: metis_da_blob::settlement::SettlementPublicValues,
    manifests: Vec<metis_da_blob::manifest::BatchManifest>,
    hashes: Vec<Vec<B256>>,
}

// Rebuild every sibling from archived global positions, independently of calldata.
fn check_publication_proof(hashes: &[B256], mut g: usize, proof: &[B256]) -> Result<()> {
    use alloy_primitives::keccak256;
    use alloy_sol_types::SolValue;
    use metis_da_blob::manifest::BLOBS_PER_GROUP;
    let leaf = keccak256(b"METIS_BLOB_GROUP_V1");
    let node = keccak256(b"METIS_BLOB_NODE_V1");
    let mut level: Vec<_> = hashes
        .chunks(BLOBS_PER_GROUP)
        .enumerate()
        .map(|(i, group)| {
            let mut data = (leaf, i as u32).abi_encode_params();
            for h in group {
                data.extend_from_slice(h.as_slice());
            }
            keccak256(data)
        })
        .collect();
    ensure!(g < level.len(), "invalid group");
    let mut siblings = Vec::new();
    while level.len() > 1 {
        if let Some(hash) = level.get(g ^ 1) {
            siblings.push(*hash);
        }
        g /= 2;
        level = level
            .chunks(2)
            .map(|pair| match pair {
                [l, r] => keccak256((node, *l, *r).abi_encode_params()),
                _ => pair[0],
            })
            .collect();
    }
    ensure!(siblings == proof, "incorrect publication proof");
    Ok(())
}

#[test]
fn archived_publication_proof() -> Result<()> {
    let vector: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/merkle-group.json"
    ))?;
    let samples: Vec<B256> = serde_json::from_value(vector["hashes"].clone())?;
    for case in vector["cases"].as_array().unwrap() {
        let total: usize = serde_json::from_value(case["total"].clone())?;
        let g: usize = serde_json::from_value(case["groupIndex"].clone())?;
        let mut proof: Vec<B256> = serde_json::from_value(case["proof"].clone())?;
        let check = |nodes: &[B256]| check_publication_proof(&samples[..total], g, nodes);
        check(&proof)?;
        proof.push(B256::ZERO);
        assert!(check(&proof).is_err());
        proof.pop();
        if !proof.is_empty() {
            assert!(check(&proof[1..]).is_err());
            proof.last_mut().unwrap()[31] ^= 1;
            assert!(check(&proof).is_err());
        }
    }
    // Exercise the same four Full and Compact inputs as the other clients.
    use alloy_sol_types::SolValue;
    use metis_da_blob::manifest::{BLOBS_PER_GROUP, BatchManifest};
    let calls: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/manifest-abi.json"
    ))?;
    let publications = calls["publications"].as_array().unwrap();
    let keys = [(1usize, 0u32), (14, 2), (193, 0), (256, 42)];
    assert_eq!(publications.len(), keys.len());
    for (call, (n, g)) in publications.iter().zip(keys) {
        assert_eq!(call["total"], n);
        assert_eq!(call["groupIndex"], g);
        let offset = g as usize * BLOBS_PER_GROUP;
        assert_eq!(call["offset"], offset);
        assert_eq!(call["count"], BLOBS_PER_GROUP.min(n - offset));
        let raw: Bytes = serde_json::from_value(call["abi"].clone())?;
        let m = BatchManifest::decode(&raw)?;
        m.verify_blob_hashes(&samples[..n])?;
        assert_eq!(
            m.id(),
            serde_json::from_value::<B256>(call["batchID"].clone())?
        );
        let words = <[B256; 8]>::abi_decode_validate(&raw)?;
        let full: Bytes = serde_json::from_value(call["full"].clone())?;
        let compact: Bytes = serde_json::from_value(call["compact"].clone())?;
        let (_, _, proof) = <([B256; 8], u32, Vec<B256>)>::abi_decode_params_validate(&full[4..])?;
        check_publication_proof(&samples[..n], g as usize, &proof)?;
        let packed = (n as u64) << 32 | u64::from(g);
        assert_eq!(call["totalAndGroupIndex"], packed);
        assert_eq!(&full[..4], &[0xd1, 0x95, 0x1e, 0xe2]);
        assert_eq!(&full[4..], (words, g, proof.as_slice()).abi_encode_params());
        assert_eq!(&compact[..4], &[0xcd, 0x12, 0xea, 0x18]);
        assert_eq!(
            &compact[4..],
            (m.metadata_commitment(), packed, proof.as_slice()).abi_encode_params()
        );
    }
    Ok(())
}

/// Each registration is the canonical 256-byte Manifest.
/// Only full publications inline the eight words. acceptRange only sends the ordered
/// IDs, packed range, replay, checkpoint and post anchor alongside P and proof.
fn check_settlement_calldata(
    fixture: &Fixture,
    name: &str,
    accepted: &serde_json::Value,
    public: metis_da_blob::settlement::SettlementPublicValues,
    data: &serde_json::Value,
) -> Result<PublishedRange> {
    use alloy_eips::eip4844::DATA_GAS_PER_BLOB;
    use alloy_sol_types::{SolCall, SolValue};
    use metis_da_blob::{manifest::BatchManifest, settlement::acceptRangeCall};
    let json = |suffix: &str| -> Result<serde_json::Value> {
        Ok(serde_json::from_slice(
            &fixture.read(&format!("{name}.{suffix}.json"))?,
        )?)
    };
    let calls = json("calldata")?;
    let cost = json("cost")?;
    let bytes = |v: &serde_json::Value| serde_json::from_value::<Bytes>(v.clone());
    let hash = |v: &serde_json::Value| serde_json::from_value::<B256>(v.clone());
    let prepared = data["Prepared"].as_array().unwrap();
    let registrations = calls["registrations"].as_array().unwrap();
    assert_eq!(registrations.len(), prepared.len());
    let mut manifests = Vec::new();
    let mut hashes = Vec::new();
    let mut words = Vec::new();
    for (item, raw) in prepared.iter().zip(registrations) {
        let encoded = bytes(raw)?;
        assert_eq!(encoded.len(), 256);
        let m = BatchManifest::decode(&encoded)?;
        assert_eq!(encoded.as_ref(), m.abi_encode());
        assert_eq!(m, serde_json::from_value(item["Manifest"].clone())?);
        assert_eq!(m.id(), hash(&item["ID"])?);
        let ordered: Vec<B256> = serde_json::from_value(item["BlobVersionedHashes"].clone())?;
        m.verify_blob_hashes(&ordered)?;
        words.push(<[B256; 8]>::abi_decode_validate(&encoded)?);
        hashes.push(ordered);
        manifests.push(m);
    }
    let claim = public.claim(&manifests)?;
    assert_eq!(public.batchCommitment, hash(&data["BatchCommitment"])?);
    assert_eq!(public.replayCommitment, hash(&data["ReplayCommitment"])?);
    assert_eq!(
        public.rangePublicationCommitment,
        hash(&data["RangePublicationCommitment"])?
    );
    assert_eq!(claim.range, hash(&data["Range"])?);
    assert_eq!(claim.range, hash(&accepted["range"])?);
    assert_eq!(
        claim.batches,
        serde_json::from_value::<Vec<B256>>(accepted["batches"].clone())?
    );
    assert_eq!(public.batchCommitment, hash(&accepted["batchCommitment"])?);
    assert_eq!(
        public.replayCommitment,
        hash(&accepted["replayCommitment"])?
    );
    assert_eq!(
        public.rangePublicationCommitment,
        hash(&accepted["rangePublicationCommitment"])?
    );
    assert_eq!(cost["acceptedID"], accepted["acceptedID"]);
    assert_eq!(cost["acceptanceGas"], accepted["gasUsed"]);
    assert_eq!(
        accepted["blobCount"],
        hashes.iter().map(Vec::len).sum::<usize>()
    );
    let publications = calls["publications"].as_array().unwrap();
    let prices = cost["publications"].as_array().unwrap();
    assert_eq!(publications.len(), prices.len());
    let mut published_bytes = 0;
    // The archive records actual Blob gas for each publication. Cross-check
    // the offsets and spans independently of the masks derived by the Guest.
    let mut coverage: Vec<_> = hashes.iter().map(|h| vec![false; h.len()]).collect();
    let mut total_blob_gas = 0;
    for (call, price) in publications.iter().zip(prices) {
        assert_eq!(call["hash"], price["hash"]);
        let input = bytes(&call["input"])?;
        let (selector, args) = input.split_at(4);
        let (index, group, proof) = match selector {
            [0xd1, 0x95, 0x1e, 0xe2] => {
                let (published, group, proof) =
                    <([B256; 8], u32, Vec<B256>)>::abi_decode_params_validate(args)?;
                let index = words
                    .iter()
                    .position(|expected| *expected == published)
                    .context("publication outside accepted list")?;
                assert_eq!(input.len(), 356 + 32 * proof.len());
                assert_eq!(
                    args,
                    (published, group, proof.as_slice()).abi_encode_params()
                );
                (index, group, proof)
            }
            [0xcd, 0x12, 0xea, 0x18] => {
                let (metadata, span, proof) =
                    <(B256, u64, Vec<B256>)>::abi_decode_params_validate(args)?;
                let index = manifests
                    .iter()
                    .position(|m| m.metadata_commitment() == metadata)
                    .context("unknown compact metadata")?;
                assert!(coverage[index].iter().any(|bit| *bit));
                assert_eq!(span >> 32, hashes[index].len() as u64);
                assert_eq!(input.len(), 132 + 32 * proof.len());
                assert_eq!(args, (metadata, span, proof.as_slice()).abi_encode_params());
                (index, span as u32, proof)
            }
            _ => anyhow::bail!("unknown publication selector"),
        };
        let gas = price["blobGas"]
            .as_u64()
            .context("missing publication Blob gas")?;
        use metis_da_blob::manifest::BLOBS_PER_GROUP;
        let g = usize::try_from(group)?;
        check_publication_proof(&hashes[index], g, &proof)?;
        let start = g * BLOBS_PER_GROUP;
        let count = BLOBS_PER_GROUP.min(hashes[index].len() - start);
        assert_eq!(gas, count as u64 * DATA_GAS_PER_BLOB);
        assert!(!coverage[index][start]);
        coverage[index][start..start + count].fill(true);
        total_blob_gas += gas;
        assert_eq!(price["calldataBytes"], input.len());
        published_bytes += input.len();
    }
    assert!(coverage.iter().flatten().all(|&covered| covered));
    assert_eq!(cost["blobGas"], total_blob_gas);
    assert_eq!(cost["publicationCalldataBytes"], published_bytes);
    // Both controlled chains use the development verifier's 32-byte proof.
    let proof = bytes(&accepted["proof"])?;
    assert_eq!(
        proof.as_ref(),
        alloy_primitives::keccak256(public.abi_encode()).as_slice()
    );
    assert_eq!(accepted["proofBytes"], proof.len());
    let input = bytes(&calls["acceptance"])?;
    assert_eq!(
        input.len(),
        4 + 32 * (19 + manifests.len() + proof.len().div_ceil(32))
    );
    assert_eq!(cost["acceptanceCalldataBytes"], input.len());
    assert_eq!(accepted["calldataBytes"], input.len());
    let expected = acceptRangeCall {
        proofConfigHash: public.proofConfigHash,
        claim,
        proof,
    };
    assert_eq!(input.as_ref(), expected.abi_encode());
    Ok(PublishedRange {
        public,
        manifests,
        hashes,
    })
}

fn check_replayed_facts(range: &mut replay::RangeReplay, data: &serde_json::Value) -> Result<()> {
    let facts: Vec<HistoryFact> = serde_json::from_value(data["Facts"].clone())?;
    assert!(range.take_history_facts().iter().eq(facts));
    Ok(())
}

fn archived_route(
    packed: serde_json::Value,
    authority: &Authority,
    network: B256,
) -> Result<(SettlementRoute, u64)> {
    let route: SettlementRoute = serde_json::from_value(packed)?;
    assert_eq!(route.network, network);
    assert_eq!(
        route.history.genesis_hash,
        B256::from(authority.genesis_hash().0)
    );
    Ok((route, authority.chain_id()))
}

/// Check the archived preimage against both the deployment and the exact ID
/// in the accepted journal. Registration on L1 is checked by the live run.
fn check_registered_checkpoint(
    route: &SettlementRoute,
    chain_id: u64,
    public: &metis_da_blob::settlement::SettlementPublicValues,
    accepted: &serde_json::Value,
    data: &serde_json::Value,
) -> Result<()> {
    let hash = |v: &serde_json::Value| serde_json::from_value::<B256>(v.clone());
    let target = &data["Target"];
    assert_eq!(target["ChainID"], chain_id.to_string());
    assert_eq!(hash(&target["GenesisHash"])?, route.history.genesis_hash);
    assert_eq!(hash(&target["Instance"])?, route.instance);
    assert_eq!(
        serde_json::from_value::<alloy_primitives::Address>(target["Address"].clone())?,
        route.address
    );
    assert_eq!(hash(&accepted["proofConfigHash"])?, public.proofConfigHash);
    assert_eq!(hash(&accepted["checkpoint"])?, public.historyCheckpointID);
    assert_ne!(public.historyCheckpointID, B256::ZERO);
    let checkpoint = serde_json::from_value(accepted["historyCheckpoint"].clone())?;
    let registered_version = serde_json::from_value(accepted["registeredHistoryVersion"].clone())?;
    route.verify_checkpoint(public, &checkpoint, registered_version)?;
    let mut facts = HistoryFacts::default();
    facts.extend(serde_json::from_value::<Vec<HistoryFact>>(
        data["Facts"].clone(),
    )?)?;
    checkpoint.check_coverage(&facts)
}

fn check_accepted_range(
    fixture: &Fixture,
    name: &str,
    data: &serde_json::Value,
    initial: &Anchor,
    route: &SettlementRoute,
    chain_id: u64,
    plan: &metis_protocol::Schedule,
) -> Result<PublishedRange> {
    use alloy_sol_types::{SolEvent, SolValue};
    use metis_da_blob::settlement::{RangeAccepted, SettlementPublicValues};
    let accepted: serde_json::Value =
        serde_json::from_slice(&fixture.read(&format!("{name}.accepted.json"))?)?;
    let bytes: Bytes = serde_json::from_value(accepted["publicValues"].clone())?;
    let public = SettlementPublicValues::decode(&bytes)?;
    let hash = |v: &serde_json::Value| serde_json::from_value::<B256>(v.clone());
    // Both chains ran with the Genesis version and no activations. Check
    // the exact fourth ABI word independently of the Solidity encoder,
    // the Rust decoder and the proof bytes retained in the archive.
    let config: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/settlement-config.json"
    ))?;
    let v1 = &config["prefixes"][0];
    assert_eq!(v1["protocolVersion"], plan.initial_version().0);
    let expected = hash(&v1["scheduleCommitment"])?;
    assert_eq!(&bytes[96..128], expected.as_slice());
    assert_eq!(public.scheduleCommitment, expected);
    // Both capacity fixtures exclusively inherit the independently
    // authenticated Ethereum Genesis anchor. No UPDATE contributes a fact.
    let facts: Vec<HistoryFact> = serde_json::from_value(data["Facts"].clone())?;
    assert_eq!(facts, [HistoryFact::from(initial)]);
    assert_eq!(public.accepted_id(), hash(&accepted["acceptedID"])?);
    check_registered_checkpoint(route, chain_id, &public, &accepted, data)?;
    let receipt: serde_json::Value =
        serde_json::from_slice(&fixture.read(&format!("{name}.receipt.json"))?)?;
    assert_eq!(receipt["status"], "0x1");
    let gas = receipt["gasUsed"]
        .as_str()
        .unwrap()
        .strip_prefix("0x")
        .unwrap();
    assert_eq!(u64::from_str_radix(gas, 16)?, accepted["gasUsed"]);
    for field in ["transactionHash", "blockHash"] {
        assert_eq!(receipt[field], accepted[field]);
    }
    let published = check_settlement_calldata(fixture, name, &accepted, public, data)?;
    let public = &published.public;
    public.statement(
        hash(&accepted["proofConfigHash"])?,
        plan,
        &published.manifests,
    )?;
    let mut matches = 0;
    for log in receipt["logs"].as_array().unwrap() {
        let topics: Vec<B256> = serde_json::from_value(log["topics"].clone())?;
        if topics.first() != Some(&RangeAccepted::SIGNATURE_HASH) {
            continue;
        }
        assert_eq!(
            serde_json::from_value::<alloy_primitives::Address>(log["address"].clone())?,
            route.address
        );
        let data: Bytes = serde_json::from_value(log["data"].clone())?;
        let event = RangeAccepted::decode_raw_log_validate(topics, &data)?;
        assert_eq!(
            (event.start, event.end),
            (
                public.parent.consensusHeight + 1,
                public.post.consensusHeight
            )
        );
        assert_eq!(
            (event.batchCommitment, event.acceptedID),
            (public.batchCommitment, public.accepted_id())
        );
        assert!(
            event
                .batches
                .into_iter()
                .eq(published.manifests.iter().map(|m| m.id()))
        );
        assert_eq!(event.proofConfigHash, public.proofConfigHash);
        assert_eq!(event.parent.abi_encode(), public.parent.abi_encode());
        assert_eq!(event.post.abi_encode(), public.post.abi_encode());
        matches += 1;
    }
    assert_eq!(matches, 1);
    Ok(published)
}

/// The archive reader rejects an Authority file that repeats a name, next to
/// the archive's own file, which it reads.
#[test]
fn archive_authority_rejects_a_repeated_name() -> Result<()> {
    let archive = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors/settlement-capacity/maximum-recovery-history.tar.gz");
    let raw = String::from_utf8(Fixture::open(archive, None)?.read("source/authority.json")?)?;
    authority_file(raw.as_bytes())?;

    // The duplicate activation case of spec/testvectors/l1-authority/cases.json.
    let repeated = raw.replacen("\"pragueTime\":", "\"pragueTime\":null,\"pragueTime\":", 1);
    ensure!(repeated != raw, "the archive's Authority has no pragueTime");
    ensure!(
        serde_json::from_str::<serde_json::Value>(&repeated).is_ok(),
        "a plain JSON value rejects the repeated name"
    );
    match authority_file(repeated.as_bytes()) {
        Ok(_) => anyhow::bail!("an Authority file that repeats pragueTime was read"),
        Err(e) => ensure!(
            e.to_string().contains("duplicate"),
            "rejected for another reason: {e}"
        ),
    }
    Ok(())
}

/// Recover unsigned carriers and compare them to the exact signed records from each accepted L1 range.
#[test]
fn maximum_recovery_settlement() -> Result<()> {
    use alloy_sol_types::SolValue;
    use metis_da_blob::manifest::MAX_BATCH_BYTES;
    use ssz::Encode;
    let archive = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors/settlement-capacity/maximum-recovery-history.tar.gz");
    let fixture = Fixture::open(
        archive,
        std::env::var_os("METIS_RECOVERY_SETTLEMENT").map(std::path::PathBuf::from),
    )?;
    let json = |path: &str| -> Result<serde_json::Value> {
        Ok(serde_json::from_slice(&fixture.read(path)?)?)
    };
    let history = json("maximum.json")?;
    let authority = authority_file(&fixture.read("source/authority.json")?)?;
    let evidence = json("source/evidence.json")?;
    let initial = authenticate(authority.as_json(), &evidence)?;
    let identity: replay::GenesisIdentity = serde_json::from_value(json("source/manifest.json")?)?;
    let (route, chain_id) =
        archived_route(json("history-route.json")?, &authority, identity.instance)?;
    let plan = metis_protocol::Schedule::new(identity.protocol_version, initial.time, vec![])?;
    let mut range = replay::RangeReplay::from_genesis(
        genesis_head(&history["Genesis"], initial.time)?,
        identity,
        None,
        authority,
        &evidence,
    )?;
    while range.head().h < 6 {
        let final_batch = range.head().h == 5;
        let name = if final_batch {
            "maximum".to_owned()
        } else {
            format!("parent-{}", range.head().h)
        };
        let data = json(&format!("{name}.inputs.json"))?;
        assert_eq!(
            data["PublishedOpenings"].as_array().unwrap().len(),
            data["Prepared"].as_array().unwrap().len()
        );
        let PublishedRange {
            public,
            manifests,
            hashes,
        } = check_accepted_range(&fixture, &name, &data, &initial, &route, chain_id, &plan)?;
        let [batch] = manifests.as_slice() else {
            anyhow::bail!("expected single recovery batch")
        };
        let prepared = json(&format!("{name}.batch.json"))?;
        assert_eq!(prepared, data["Prepared"][0]);
        assert_eq!(
            metis_da_blob::settlement::StateAnchor::from_head(range.head(), range.outbox())
                .abi_encode(),
            public.parent.abi_encode()
        );
        assert_eq!(
            (batch.start_height, batch.end_height),
            (range.head().h + 1, public.post.consensusHeight)
        );
        assert_eq!(batch.replay_commitment, public.replayCommitment);
        assert_eq!(batch.network_instance_id, public.network);
        assert_eq!(range.head(), &common_head(&data["Parent"])?);
        ensure!(
            public.post.consensusHeight > range.head().h
                && public.post.consensusHeight <= if final_batch { 6 } else { 5 },
            "invalid recovery range"
        );
        let carriers = fixture.read(&format!("{name}.blobs"))?;
        let (blobs, tail) = carriers.as_chunks::<{ metis_da_blob::BLOB_BYTES }>();
        ensure!(tail.is_empty(), "incomplete blob");
        let schedule = public.witness_schedule(identity.protocol_version, &plan)?;
        let mut signatures = signature_verifier(batch, schedule)?;
        let statement = batch.bind_replay_with(
            schedule,
            batch.id(),
            (&hashes[0], blobs),
            &serde_json::from_value(data["PublishedOpenings"][0].clone())?,
            MAX_BATCH_BYTES,
            |inputs| {
                use metis_protocol::normal::ReplayRecord;
                let h = inputs.header.height;
                let step = &history["Steps"][usize::try_from(h - 1)?];
                let original: Bytes = serde_json::from_value(step["Record"].clone())?;
                let signed = ReplayRecord::decode_canonical(&original)?;
                assert_eq!(inputs.as_ssz_bytes(), signed.replay_inputs().as_ssz_bytes());
                signatures.push(
                    &inputs,
                    &signed.signer_keys.iter().collect::<Vec<_>>(),
                    &signed.signatures(),
                    &signed.key_reveal_witnesses,
                )?;
                let witness: Bytes = serde_json::from_value(step["Witness"].clone())?;
                let (header, requests): (Bytes, Vec<Bytes>) = if signed.header.kind == 1 {
                    (
                        serde_json::from_value(step["Header"].clone())?,
                        serde_json::from_value::<Option<Vec<Bytes>>>(step["Requests"].clone())?
                            .unwrap_or_default(),
                    )
                } else {
                    (Bytes::new(), vec![])
                };
                if final_batch {
                    assert_eq!((h, signed.header.kind, original.len()), (6, 3, 1_059_954));
                }
                range.advance_signed(schedule, &original, &witness, &header, &requests, None)?;
                Ok(())
            },
        )?;
        assert_eq!(range.head(), &common_head(&data["Post"])?);
        assert_eq!(statement, batch.statement());
        assert_eq!(signatures.finish()?.encode().len(), 152);
        check_replayed_facts(&mut range, &data)?;
        assert_eq!(
            metis_da_blob::settlement::StateAnchor::from_head(range.head(), range.outbox())
                .abi_encode(),
            public.post.abi_encode()
        );
    }
    Ok(())
}

fn signature_verifier<'a>(
    m: &metis_da_blob::manifest::BatchManifest,
    schedule: metis_protocol::ReplaySchedule<'a>,
) -> Result<metis_protocol::signature_batch::SignatureBatchVerifier<'a>> {
    use metis_protocol::{
        SignatureProofVersion,
        signature_batch::{SignatureBatchVerifier, SignaturePublicValues},
    };
    let values = SignaturePublicValues {
        network_instance_id: m.network_instance_id,
        protocol_version: schedule
            .selected_version()
            .context("expected authenticated prefix")?,
        signature_proof_version: SignatureProofVersion::V1,
        start_height: m.start_height,
        end_height: m.end_height,
        parent_block_id: m.parent_block_id,
        last_block_id: m.last_block_id,
        auth_list_commitment: m.auth_list_commitment,
    };
    SignatureBatchVerifier::new(values, SignatureProofVersion::V1, schedule)
}

/// Verify separate 133-position and single-position masks in one acceptance.
#[test]
fn capacity_batch_133() -> Result<()> {
    let work = std::env::var_os("METIS_CAPACITY_RUN").map(std::path::PathBuf::from);
    let archive = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors/settlement-capacity/history.tar.gz");
    check_capacity(Fixture::open(archive, work)?, &[("capacity", &[133, 1])])
}

/// Check a full publication bitmap and its successor under one acceptance.
#[test]
fn capacity_batch() -> Result<()> {
    let work = std::env::var_os("METIS_CAPACITY_RUN").map(std::path::PathBuf::from);
    let archive = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors/settlement-capacity/history-256.tar.gz");
    check_capacity(Fixture::open(archive, work)?, &[("capacity", &[256, 1])])
}

/// Independently verify the two transactions in a separate single-Batch run.
/// This branch cannot satisfy the mandatory two-Batch archive regression.
#[test]
#[ignore = "requires a live 256-Blob single-Batch run and its separately accepted successor"]
fn capacity_single_batch() -> Result<()> {
    let dir = std::env::var_os("METIS_CAPACITY_RUN").context("missing METIS_CAPACITY_RUN")?;
    check_capacity(
        Fixture::Directory(dir.into()),
        &[("next", &[256]), ("tail", &[1])],
    )
}

fn check_capacity(history: Fixture, ranges: &[(&str, &[usize])]) -> Result<()> {
    use alloy_sol_types::SolValue;
    use metis_da_blob::manifest::ReplayAccumulator;
    let read = |path: &str| history.read(path);
    let json =
        |path: &str| -> Result<serde_json::Value> { Ok(serde_json::from_slice(&read(path)?)?) };
    let identity: replay::GenesisIdentity = serde_json::from_value(json("source/manifest.json")?)?;
    let authority = authority_file(&read("source/authority.json")?)?;
    let evidence = json("source/evidence.json")?;
    let initial = authenticate(authority.as_json(), &evidence)?;
    let (route, chain_id) =
        archived_route(json("history-route.json")?, &authority, identity.instance)?;
    let plan = metis_protocol::Schedule::new(identity.protocol_version, initial.time, vec![])?;
    let mut range = replay::RangeReplay::from_genesis(
        common_head(&json(&format!("{}.inputs.json", ranges[0].0))?["Parent"])?,
        identity,
        None,
        authority,
        &evidence,
    )?;
    for &(name, expected_counts) in ranges {
        let data = json(&format!("{name}.inputs.json"))?;
        assert_eq!(
            data["PublishedOpenings"].as_array().unwrap().len(),
            data["Prepared"].as_array().unwrap().len()
        );
        let PublishedRange {
            public,
            manifests,
            hashes,
        } = check_accepted_range(&history, name, &data, &initial, &route, chain_id, &plan)?;
        assert_eq!(range.head(), &common_head(&data["Parent"])?);
        assert_eq!(
            metis_da_blob::settlement::StateAnchor::from_head(range.head(), range.outbox())
                .abi_encode(),
            public.parent.abi_encode()
        );
        assert!(
            hashes
                .iter()
                .map(Vec::len)
                .eq(expected_counts.iter().copied())
        );
        let carriers = read(&format!("{name}.blobs"))?;
        let (mut blobs, tail) = carriers.as_chunks::<{ metis_da_blob::BLOB_BYTES }>();
        ensure!(tail.is_empty(), "incomplete blob");
        let schedule = public.witness_schedule(identity.protocol_version, &plan)?;
        let mut union = HistoryFacts::default();
        for (i, (m, ordered)) in manifests.iter().zip(hashes).enumerate() {
            assert_eq!(m.start_height, range.head().h + 1);
            assert_eq!(range.head(), &common_head(&data["Prepared"][i]["Parent"])?);
            let mut accum = ReplayAccumulator::with_schedule(m, schedule)?;
            let mut signatures = signature_verifier(m, schedule)?;
            for h in m.start_height..=m.end_height {
                accum.push(&read(&format!("history/{h}.ssz"))?)?;
            }
            assert_eq!(accum.finish()?, m.replay_commitment);
            let (current, rest) = blobs
                .split_at_checked(ordered.len())
                .context("missing batch blobs")?;
            blobs = rest;
            let recovered = m.bind_replay_with(
                schedule,
                m.id(),
                (&ordered, current),
                &serde_json::from_value(data["PublishedOpenings"][i].clone())?,
                metis_da_blob::manifest::MAX_BATCH_BYTES,
                |record| {
                    use metis_protocol::normal::ReplayRecord;
                    use ssz::Encode;
                    let h = record.header.height;
                    let raw = read(&format!("history/{h}.ssz"))?;
                    let signed = ReplayRecord::decode_canonical(&raw)?;
                    assert_eq!(record.as_ssz_bytes(), signed.replay_inputs().as_ssz_bytes());
                    signatures.push(
                        &record,
                        &signed.signer_keys.iter().collect::<Vec<_>>(),
                        &signed.signatures(),
                        &signed.key_reveal_witnesses,
                    )?;
                    range
                        .advance_signed(
                            schedule,
                            &raw,
                            &read(&format!("history/{h}.witness.rlp"))?,
                            &read(&format!("history/{h}.header.rlp"))?,
                            &[],
                            None,
                        )
                        .map(|_| ())
                },
            )?;
            assert_eq!(recovered, m.statement());
            assert_eq!(signatures.finish()?.encode().len(), 152);
            assert_eq!(range.head().h, m.end_height);
            assert_eq!(range.head().block_id, m.last_block_id.0);
            let facts = range.take_history_facts();
            assert!(facts.iter().eq([HistoryFact::from(&initial)]));
            union.extend(facts.iter())?;
        }
        assert!(blobs.is_empty());
        assert_eq!(range.head(), &common_head(&data["Post"])?);
        assert_eq!(
            metis_da_blob::settlement::StateAnchor::from_head(range.head(), range.outbox())
                .abi_encode(),
            public.post.abi_encode()
        );
        assert!(union.iter().eq(serde_json::from_value::<Vec<HistoryFact>>(
            data["Facts"].clone()
        )?));
    }
    Ok(())
}

fn common_head(v: &serde_json::Value) -> Result<metis_protocol::normal::Head> {
    let hash =
        |key: &str| -> Result<[u8; 32]> { Ok(serde_json::from_value::<B256>(v[key].clone())?.0) };
    Ok(metis_protocol::normal::Head {
        h: v["H"].as_u64().unwrap(),
        e: v["E"].as_u64().unwrap(),
        time: v["Time"].as_u64().unwrap(),
        block_id: hash("BlockID")?,
        consensus_root: hash("ConsensusRoot")?,
        execution_hash: hash("ExecutionHash")?,
        execution_root: hash("ExecutionRoot")?,
    })
}

#[test]
fn source_normals() -> Result<()> {
    source_replay("source-history.tar.gz", None)?;
    source_replay("gloas-history.tar.gz", None)
}

#[test]
fn source_update_fees() -> Result<()> {
    let fees = history::read(Path::new("../../spec/testvectors/source-update-fees.json"))?;
    source_replay("source-history.tar.gz", Some(&fees))
}

#[test]
fn historical_da_price() -> Result<()> {
    use metis_da_blob::manifest::{MAX_BATCH_BYTES, visit_proven_stream};
    use ssz::Encode;

    let vectors = Path::new("../../spec/testvectors");
    let groups = history::read(&vectors.join("da/price-history.json.gz"))?;
    let archive = Fixture::open(vectors.join("source-history.tar.gz"), None)?;
    let json =
        |name| -> Result<serde_json::Value> { Ok(serde_json::from_slice(&archive.read(name)?)?) };
    let authority = authority_file(&archive.read("authority.json")?)?;
    let evidence = json("evidence.json")?;
    let initial = authenticate(authority.as_json(), &evidence)?;
    let start = || {
        replay::RangeReplay::from_genesis(
            genesis_head(&json("commitments.json")?, initial.time)?,
            serde_json::from_value(json("manifest.json")?)?,
            None,
            authority.clone(),
            &evidence,
        )
    };
    let mut signed = start()?;
    let mut parent = start()?.into_state();
    let bytes = |v: &serde_json::Value| -> Result<Bytes> { Ok(serde_json::from_value(v.clone())?) };
    let groups = groups.as_array().context("price batches")?;
    assert_eq!(groups.len(), 2);
    for (group, end) in groups.iter().zip([101, 103]) {
        let manifest = &group["Manifest"];
        assert_eq!(manifest["endHeight"], end);
        assert_eq!(
            bytes(&manifest["parentBlockId"])?.as_ref(),
            signed.head().block_id
        );
        let mut state = parent.batch(metis_protocol::ProtocolVersion::V1, end)?;
        let mut steps = group["Steps"].as_array().context("missing steps")?.iter();
        let published = signed.parent_state()?.published.into();
        visit_proven_stream(
            &bytes(&group["Stream"])?,
            published,
            MAX_BATCH_BYTES,
            |input, anchor| {
                let step = steps.next().context("extra DA record")?;
                let row = &step["Transition"];
                let raw = bytes(&step["Signed"])?;
                let record = ReplayRecord::decode_canonical(&raw)?;
                let encoded = input.as_ssz_bytes();
                assert_eq!(encoded, record.replay_inputs().as_ssz_bytes());
                assert_eq!(encoded, bytes(&row["Replay"])?);
                assert_eq!(input.header.parent_id, signed.head().block_id);
                let h = input.header.height;
                assert_eq!(anchor.is_some(), matches!(h, 1 | 100));
                let witness = bytes(&row["Witness"])?;
                let header = bytes(&row["Header"])?;
                let requests: Vec<Bytes> = serde_json::from_value(row["Requests"].clone())?;
                let source = row.get("Source");
                if h >= 100 {
                    let mut stale = input.clone();
                    stale.body.da_gas_price += 1;
                    let err = state.advance(stale, &witness, &header, &requests, source);
                    assert_eq!(
                        err.expect_err("accepted stale root").to_string(),
                        "record differs from committed body"
                    );

                    // Each negative record has a fresh BodyRoot, BlockID and validator
                    // signature. Both verifiers must reach the authenticated price check.
                    let wrong = bytes(&step["WrongPrice"])?;
                    let changed = ReplayRecord::decode_canonical(&wrong)?.replay_inputs();
                    assert_ne!(changed.header.body_root, input.header.body_root);
                    assert_ne!(changed.body.da_gas_price, input.body.da_gas_price);
                    let full = signed.advance(&wrong, &witness, &header, &requests, source);
                    let conditional = state.advance(changed, &witness, &header, &requests, source);
                    for err in [full.err(), conditional.err()] {
                        assert_eq!(
                            err.expect("accepted false price").to_string(),
                            "result DA gas price differs from authenticated parent"
                        );
                    }
                }
                let output = signed.advance(&raw, &witness, &header, &requests, source)?;
                let recovered = state.advance_export(&serde_json::to_vec(row)?)?;
                assert_eq!(output, recovered.block);
                assert_eq!(signed.head(), state.head());
                if h >= 100 {
                    let (kind, price, e, count, charge) = match h {
                        100 => (1, 35_499, 80, 2, 6_176_826),
                        101 => (2, 13_941, 80, 0, 0),
                        102 => (3, 13_941, 80, 0, 0),
                        103 => (1, 13_941, 81, 1, 2_425_734),
                        _ => unreachable!(),
                    };
                    assert_eq!(input.header.kind, kind);
                    assert_eq!(input.body.da_gas_price, price);
                    assert_eq!(state.head().e, e);
                    assert_eq!(output.is_some(), count != 0);
                    if let Some(block) = output {
                        assert_eq!(block.environment.da_price, price);
                        assert_eq!(block.results.len(), count);
                        let candidate =
                            Input::from_ssz_bytes(&record.original_input).expect("NORMAL input");
                        assert_eq!(candidate.transactions.len(), count);
                        let units = input
                            .body
                            .context
                            .protocol_version
                            .rules()?
                            .da_envelope_units;
                        for tx in &candidate.transactions {
                            assert_eq!(metis_da_fees::meter(tx, units)? * price, charge);
                        }
                    }
                }
                Ok(())
            },
        )?;
        assert!(steps.next().is_none());
        let shard = state.seal_shard()?;
        assert_eq!(shard.post, signed.parent_state()?);
        assert_eq!(
            bytes(&manifest["lastBlockId"])?.as_ref(),
            signed.head().block_id
        );
        assert_eq!(
            bytes(&manifest["authListCommitment"])?.as_ref(),
            shard.cumulative.auth.0
        );
        assert_eq!(
            bytes(&manifest["replayCommitment"])?.as_ref(),
            shard.cumulative.replay.0
        );
        parent = state.finish_batch()?;
    }
    Ok(())
}

fn source_replay(sample: &str, fees: Option<&serde_json::Value>) -> Result<()> {
    let archive = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors")
        .join(sample);
    let history = Fixture::open(archive, None)?;
    let read = |entry: &str| history.read(entry);
    let json =
        |entry: &str| -> Result<serde_json::Value> { Ok(serde_json::from_slice(&read(entry)?)?) };
    let manifest = json("manifest.json")?;
    let authority = authority_file(&read("authority.json")?)?;
    let evidence = json("evidence.json")?;
    let initial = authenticate(authority.as_json(), &evidence)?;
    let commitments = json("commitments.json")?;
    let mut wrong = genesis_head(&commitments, initial.time)?;
    wrong.block_id[0] ^= 1;
    let rejected = replay::RangeReplay::from_genesis(
        wrong,
        serde_json::from_value(manifest.clone())?,
        None,
        authority.clone(),
        &evidence,
    );
    assert_eq!(
        rejected
            .err()
            .expect("wrong Genesis ID accepted")
            .to_string(),
        "invalid Genesis BlockID"
    );
    let start = || {
        replay::RangeReplay::from_genesis(
            genesis_head(&commitments, initial.time)?,
            serde_json::from_value(manifest.clone())?,
            None,
            authority.clone(),
            &evidence,
        )
    };
    let mut range = start()?;
    let mut unsigned = start()?
        .into_state()
        .batch(metis_protocol::ProtocolVersion::V1, 5)?;
    let mut published = initial;
    let mut pending = None;
    let mut retry: Option<replay::StateReplay<'_>> = None;
    let mut vault_balance = None;
    let bytes = |v: &serde_json::Value, key: &str| -> Result<Bytes> {
        Ok(serde_json::from_value(v[key].clone())?)
    };
    let vault = metis_protocol::addresses::L2_OPERATIONS_VAULT;
    for h in 1..=5 {
        let fee_successor = fees.filter(|_| h == 5);
        let raw = match fee_successor {
            Some(v) => bytes(v, "Record")?.to_vec(),
            None => read(&format!("{h}.ssz"))?,
        };
        let r = ReplayRecord::decode_canonical(&raw)?;
        let witness = match fee_successor {
            Some(v) => bytes(v, "Witness")?.to_vec(),
            None => read(&format!("{h}.witness.rlp"))?,
        };
        let header = match (fee_successor, r.header.kind, r.body.predicate()) {
            (Some(v), 1, _) => bytes(v, "Header")?.to_vec(),
            (_, 1, _) => read(&format!("{h}.header.rlp"))?,
            (_, 3, INVALID_EXECUTION_HASH | INVALID_EXECUTION_BLOCK_SIZE) => {
                read(&format!("{h}.candidate-header.rlp"))?
            }
            _ => vec![],
        };
        let source = if h <= 2 {
            Some(json(&format!("{h}.history.json"))?)
        } else {
            None
        };
        let inputs = match (fees, h) {
            (Some(v), 4 | 5) => {
                use metis_protocol::normal::ReplayInputs;
                use ssz::Encode;
                let raw = bytes(v, if h == 4 { "UpdateInputs" } else { "NextInputs" })?;
                let inputs =
                    ReplayInputs::from_ssz_bytes(&raw).expect("canonical Go DA replay inputs");
                assert_eq!(inputs.as_ssz_bytes(), raw);
                assert_eq!(r.replay_inputs().as_ssz_bytes(), raw);
                inputs
            }
            _ => r.replay_inputs(),
        };
        let public = range.advance(&raw, &witness, &header, &[], source.as_ref())?;
        let recovered = unsigned.advance(inputs, &witness, &header, &[], source.as_ref())?;
        assert_eq!(public, recovered.block);
        assert_eq!(unsigned.head(), range.head());
        if let Some(source) = &source {
            pending = Some(successor(authority.as_json(), &published, source)?);
        }
        let mut expected = vec![HistoryFact::from(&published)];
        if let Some(update) = &pending {
            expected.push(HistoryFact::from(update));
        }
        let used = range.take_history_facts();
        let shard = unsigned.seal_shard()?;
        assert_eq!(used, shard.facts);
        assert_eq!(shard.post, range.parent_state()?);
        if let Some(mut cold) = retry.take() {
            // The signed and warm cursors remember the H2 UPDATE. A cold
            // continuation after a CL-only result must open it again.
            let before = cold.head().clone();
            assert_eq!(
                cold.advance(r.replay_inputs(), &witness, &header, &[], None)
                    .err()
                    .context("reused an absent UPDATE")?
                    .to_string(),
                "missing authenticated publication"
            );
            assert_eq!(cold.head(), &before);
            let next = cold.advance(
                r.replay_inputs(),
                &witness,
                &header,
                &[],
                Some(&json("2.history.json")?),
            )?;
            assert_eq!(next.block, public);
            let resumed = cold.seal_shard()?;
            assert_eq!(resumed.post, shard.post);
            assert_eq!(resumed.cumulative, shard.cumulative);
            assert_eq!(resumed.facts, shard.facts);
        }
        if matches!(h, 2 | 3) {
            let opening = replay::ParentOpening {
                consensus: r.header.clone(),
                execution: decode_exact(&read("1.header.rlp")?)?,
                published: successor(
                    authority.as_json(),
                    &authenticate(authority.as_json(), &evidence)?,
                    &json("1.history.json")?,
                )?,
            };
            retry = Some(
                replay::StateParent::from_approved(
                    metis_protocol::ReplaySchedule::client(shard.post.instance),
                    shard.post.clone(),
                    opening,
                )?
                .resume(&shard)?,
            );
        }
        assert_eq!(
            used.iter().collect::<Vec<_>>(),
            expected,
            "facts at {sample} H{h}"
        );
        if public.is_some()
            && let Some(update) = pending.take()
        {
            published = update;
        }
        assert_eq!(
            public.is_some(),
            h == 1 || h == 4 || fee_successor.is_some(),
            "unexpected execution result at {sample} H{h}"
        );

        if let (Some(v), Some(output)) = (fees, public) {
            let bal = match fee_successor {
                Some(v) => bytes(v, "BAL")?.to_vec(),
                None => read(&format!("{h}.bal.rlp"))?,
            };
            let el: alloy_consensus::Header = decode_exact(&header)?;
            assert_eq!(
                el.block_access_list_hash,
                Some(alloy_primitives::keccak256(&bal))
            );
            let row = rlp_list(&bal)?
                .into_iter()
                .map(rlp_list)
                .collect::<Result<Vec<_>>>()?
                .into_iter()
                .find(|row| decode_exact::<alloy_primitives::Address>(row[0]).ok() == Some(vault))
                .expect("Operations Vault missing from authenticated BAL");
            let changes = rlp_list(row[3])?;
            let change = rlp_list(changes[0])?;
            assert_eq!(changes.len(), 1);
            assert_eq!(decode_exact::<u64>(change[0])?, 1);
            let balance = decode_exact::<alloy_primitives::U256>(change[1])?;
            if h >= 4 {
                let (price, charge, key) = if h == 4 {
                    (35_499, 6_176_826, "UpdateHead")
                } else {
                    (13_941, 2_425_734, "NextHead")
                };
                assert_eq!(output.environment.da_price, price);
                assert_eq!(output.results.len(), 1);
                assert!(output.results[0].success);
                let input = Input::from_ssz_bytes(&r.original_input).expect("NORMAL candidate");
                assert_eq!(
                    metis_da_fees::meter(
                        &input.transactions[0],
                        r.body.context.protocol_version.rules()?.da_envelope_units
                    )?,
                    174
                );
                use alloy_consensus::{Transaction, TxEnvelope};
                use alloy_eips::eip2718::Decodable2718;
                let tx = TxEnvelope::decode_2718_exact(&input.transactions[0])?;
                let total_fee = alloy_primitives::U256::from(output.results[0].gas_used)
                    * alloy_primitives::U256::from(
                        tx.effective_gas_price(Some(output.environment.base_fee)),
                    )
                    + alloy_primitives::U256::from(charge);
                assert_eq!(
                    total_fee,
                    serde_json::from_value::<alloy_primitives::U256>(
                        v["TotalFees"][(h - 4) as usize].clone()
                    )?
                );
                assert_eq!(
                    balance - vault_balance.unwrap(),
                    alloy_primitives::U256::from(charge)
                );
                assert_eq!(range.head(), &common_head(&v[key])?);
                assert_eq!(output.post_root.0, range.head().execution_root);
            }
            vault_balance = Some(balance);
        }
    }
    if fees.is_none() {
        assert_eq!(range.head(), &common_head(&json("head.json")?)?);
    }
    Ok(())
}

#[test]
#[ignore = "requires the two live devnet exports"]
fn isolated_networks() -> Result<()> {
    let work = std::path::PathBuf::from(std::env::var("METIS_ISOLATION_RUN")?);
    for (local, foreign) in [("a", "b"), ("b", "a")] {
        let path = work.join(local).join("export");
        let read = |name: &str| std::fs::read(path.join(name));
        let json =
            |name: &str| -> Result<serde_json::Value> { Ok(serde_json::from_slice(&read(name)?)?) };
        let authority = authority_file(&read("authority.json")?)?;
        let evidence = json("evidence.json")?;
        let initial = authenticate(authority.as_json(), &evidence)?;
        let mut range = replay::RangeReplay::from_genesis(
            genesis_head(&json("commitments.json")?, initial.time)?,
            serde_json::from_value(json("manifest.json")?)?,
            None,
            authority,
            &evidence,
        )?;
        let other = work.join(foreign).join("export");
        let err = range
            .advance(
                &std::fs::read(other.join("1.ssz"))?,
                &std::fs::read(other.join("1.witness.rlp"))?,
                &[],
                &[],
                None,
            )
            .expect_err("accepted another network's signed history");
        assert_eq!(err.to_string(), "Witness common head mismatch");
        let expected = common_head(&json("head.json")?)?;
        for h in 1..=expected.h {
            let raw = read(&format!("{h}.ssz"))?;
            let signed =
                ReplayRecord::from_ssz_bytes(&raw).map_err(|e| anyhow::anyhow!("{e:?}"))?;
            assert_eq!(signed.header.kind, 1);
            range.advance(
                &raw,
                &read(&format!("{h}.witness.rlp"))?,
                &read(&format!("{h}.header.rlp"))?,
                &[],
                None,
            )?;
        }
        assert_eq!(range.head(), &expected);
    }
    Ok(())
}

/// Another root than the one a parent state has applied.
fn other_applied(applied: replay::Applied) -> replay::Applied {
    match applied {
        replay::Applied::Root(mut root) => {
            root[0] ^= 1;
            replay::Applied::Root(root)
        }
        replay::Applied::Unprojected => replay::Applied::Root([1; 32]),
    }
}

fn genesis_head(v: &serde_json::Value, time: u64) -> Result<metis_protocol::normal::Head> {
    common_head(
        &serde_json::json!({"H":0,"E":0,"Time":time,"BlockID":v["GenesisBlockID"],"ConsensusRoot":v["ConsensusStateRoot"],
        "ExecutionHash":v["ExecutionBlockHash"],"ExecutionRoot":v["ExecutionStateRoot"]}),
    )
}

#[test]
#[ignore = "requires the controlled bridge archive with finalized settlement ranges"]
fn bridge_ranges() -> Result<()> {
    use alloy_primitives::U256;
    use alloy_sol_types::SolValue;
    use metis_da_blob::settlement::SettlementPublicValues;
    use metis_protocol::bridge::SourceDomain;
    let dir = std::path::PathBuf::from(std::env::var("METIS_BRIDGE_RUN")?);
    let json = |p: &str| -> Result<serde_json::Value> {
        Ok(serde_json::from_slice(&std::fs::read(dir.join(p))?)?)
    };
    let auth = authority_file(&std::fs::read(dir.join("source/authority.json"))?)?;
    let proof = json("source/evidence.json")?;
    let initial = authenticate(auth.as_json(), &proof)?;
    let m = json("source/manifest.json")?;
    let instance = serde_json::from_value(m["Instance"].clone())?;
    let chain = m["ChainID"].as_u64().unwrap();
    let b = &m["GenericBridge"];
    // Genesis binds proxy and Registry identity. A checkpoint's version
    // comes from checkpointVersions[id] at registration, independently.
    let (route, chain_id) = archived_route(json("route.json")?, &auth, instance)?;
    let address =
        |v: &serde_json::Value| serde_json::from_value::<alloy_primitives::Address>(v.clone());
    let hash = |v: &serde_json::Value| serde_json::from_value::<B256>(v.clone());
    assert_eq!(b["L1ChainID"], chain_id);
    assert_eq!(route.history.history_instance, hash(&b["HistoryInstance"])?);
    assert_eq!(route.instance, hash(&b["SettlementInstance"])?);
    assert_eq!(route.address, address(&b["Settlement"]["Account"])?);
    assert_eq!(route.registry, address(&b["HistoryRegistry"]["Account"])?);
    assert_eq!(
        route.registry_code_hash,
        hash(&b["HistoryRegistry"]["CodeHash"])?
    );
    let source = SourceDomain {
        sourceChainId: U256::from(chain),
        sourceNetworkInstanceId: instance,
        targetChainId: U256::from(b["L1ChainID"].as_u64().unwrap()),
        targetNetworkInstanceId: B256::from(auth.genesis_hash().0),
        outboxInstanceId: serde_json::from_value(b["L2OutboxInstanceID"].clone())?,
        bridgeVersion: serde_json::from_value(b["L2BridgeVersion"].clone())?,
        direction: 1,
    };
    let domain = source.hash()?;
    let identity: replay::GenesisIdentity = serde_json::from_value(m)?;
    let start = || {
        replay::RangeReplay::from_genesis(
            genesis_head(&json("source/commitments.json")?, initial.time)?,
            identity,
            Some(domain),
            auth.clone(),
            &proof,
        )
    };
    let mut range = start()?;
    let mut state = start()?.into_state();
    let mut updates = Vec::new();
    let mut execution = Vec::new();
    let generic = [
        ("first", None),
        ("enabled", Some(1)),
        ("alternate", Some(1)),
        ("next", Some(1)),
        ("static-history", Some(2)),
    ];
    // DUSD sends a third message under mapping v2 to open the next epoch.
    let asset_result = dir.join("asset-result.json").is_file();
    let returned = if asset_result && json("asset-result.json")?["kind"] == "asset" {
        3
    } else {
        2
    };
    let asset = [
        ("asset-bootstrap", None),
        ("asset-enabled", Some(0)),
        ("asset-minted", Some(0)),
        ("asset-return", Some(returned)),
        ("asset-refunded", Some(returned)),
    ];
    let batches: &[_] = if asset_result {
        &asset
    } else if dir.join("empty.accepted.json").is_file() {
        &[("first", None), ("empty", Some(0)), ("one", Some(1))]
    } else {
        &generic
    };
    for &(name, count) in batches {
        let accepted = json(&format!("{name}.accepted.json"))?;
        let pv: Bytes = serde_json::from_value(accepted["publicValues"].clone())?;
        let public = SettlementPublicValues::decode(&pv)?;
        let inputs = json(&format!("{name}.inputs.json"))?;
        check_registered_checkpoint(&route, chain_id, &public, &accepted, &inputs)?;
        let manifests: Vec<_> = inputs["Prepared"]
            .as_array()
            .unwrap()
            .iter()
            .map(|batch| serde_json::from_value(batch["Manifest"].clone()))
            .collect::<Result<_, _>>()?;
        public.claim(&manifests)?;
        assert_eq!(
            metis_da_blob::settlement::StateAnchor::from_head(range.head(), range.outbox())
                .abi_encode(),
            public.parent.abi_encode()
        );
        let mut facts = HistoryFacts::default();
        for manifest in &manifests {
            assert_eq!(manifest.start_height, range.head().h + 1);
            let mut batch = state.batch(identity.protocol_version, manifest.end_height)?;
            let mut next = None;
            for h in manifest.start_height..=manifest.end_height {
                let base = dir.join(format!("history/{h}"));
                let read = |ext: &str| std::fs::read(base.with_extension(ext));
                let history = if base.with_extension("history.json").is_file() {
                    Some(serde_json::from_slice(&read("history.json")?)?)
                } else {
                    None
                };
                let req: Vec<Bytes> = serde_json::from_slice(&read("requests.json")?)?;
                let raw = read("ssz")?;
                let signed = ReplayRecord::decode_canonical(&raw)?;
                let parent = range.outbox();
                let header = if signed.header.kind == 1 {
                    execution = read("header.rlp")?;
                    &execution[..]
                } else {
                    ensure!(signed.header.kind == 2, "expected NO_REVEAL");
                    &[]
                };
                let witness = read("witness.rlp")?;
                let block = range.advance(&raw, &witness, header, &req, history.as_ref())?;
                let step = batch.advance(
                    signed.replay_inputs(),
                    &witness,
                    header,
                    &req,
                    history.as_ref(),
                )?;
                assert_eq!(step.block, block);
                if signed.header.kind == 2 {
                    assert_eq!(range.outbox(), parent);
                } else if let Some(history) = history {
                    updates.push(history);
                }
                let shard = batch.seal_shard()?;
                assert_eq!(shard.post, range.parent_state()?);
                facts.extend(shard.facts.iter())?;
                if h == manifest.end_height {
                    assert_eq!(shard.cumulative.replay, manifest.replay_commitment);
                    assert_eq!(shard.cumulative.auth, manifest.auth_list_commitment);
                }
                // Reopen active Outboxes at Batch boundaries, including the
                // CL-only parent of a send, and inside a multi-height Batch.
                if shard.post.outbox.is_some()
                    && (h == manifest.start_height || h == manifest.end_height)
                {
                    let published = updates
                        .iter()
                        .try_fold(authenticate(auth.as_json(), &proof)?, |p, u| {
                            successor(auth.as_json(), &p, u)
                        })?;
                    let opening = replay::ParentOpening {
                        consensus: signed.header.clone(),
                        execution: decode_exact(&execution)?,
                        published,
                    };
                    let schedule = metis_protocol::ReplaySchedule::client(instance);
                    let cold = replay::StateParent::from_approved(
                        schedule,
                        range.parent_state()?,
                        opening,
                    )?;
                    if h == manifest.end_height {
                        next = Some(cold);
                    } else {
                        batch = cold.resume(&shard)?;
                    }
                }
            }
            let finished = batch.finish_batch()?;
            state = next.unwrap_or(finished);
        }
        assert!(facts.iter().eq(serde_json::from_value::<Vec<HistoryFact>>(
            inputs["Facts"].clone()
        )?));
        assert_eq!(range.head(), &common_head(&inputs["Post"])?);
        check_replayed_facts(&mut range, &inputs)?;
        assert_eq!(
            metis_da_blob::settlement::StateAnchor::from_head(range.head(), range.outbox())
                .abi_encode(),
            public.post.abi_encode()
        );
        assert_eq!(
            range.outbox().map(|c| (c.identity, c.count)),
            count.map(|n| (domain, n))
        );
        assert_eq!(
            public.accepted_id(),
            serde_json::from_value::<B256>(accepted["acceptedID"].clone())?
        );
    }
    Ok(())
}

/// Record, Witness, header and History of one height.
type Inputs = (Vec<u8>, Vec<u8>, Vec<u8>, Option<serde_json::Value>);

/// Starting at a non-Genesis parent and replaying the rest of the archive
/// reaches the same head as replaying it from Genesis. The parent's L1 source
/// is opened by the next height's CL frontier, and its L1Origin record and
/// execution header by the next height's execution witness.
#[test]
fn source_resume() -> Result<()> {
    use alloy_primitives::U256;
    use ssz::Encode;

    // Only an archive whose height after the parent publishes a new source
    // opens the parent's source leaf in its Witness. The other archives plan
    // a successor and return to the published source without installing it,
    // so no Witness of theirs opens the leaf; a node serves the opening for
    // such a parent from its stored state.
    for (sample, last, parent) in [
        ("source-history.tar.gz", 5, 3),
        ("gloas-history.tar.gz", 5, 3),
    ] {
        let archive = Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../spec/testvectors")
            .join(sample);
        let history = Fixture::open(archive, None)?;
        let read = |entry: &str| history.read(entry);
        let json = |entry: &str| -> Result<serde_json::Value> {
            Ok(serde_json::from_slice(&read(entry)?)?)
        };
        let manifest = json("manifest.json")?;
        let authority = authority_file(&read("authority.json")?)?;
        let evidence = json("evidence.json")?;
        let initial = authenticate(authority.as_json(), &evidence)?;
        let commitments = json("commitments.json")?;
        let identity: replay::GenesisIdentity = serde_json::from_value(manifest.clone())?;
        let schedule = metis_protocol::ReplaySchedule::client(identity.instance);
        let mut genesis = replay::RangeReplay::from_genesis(
            genesis_head(&commitments, initial.time)?,
            identity,
            None,
            authority.clone(),
            &evidence,
        )?;
        let execution_genesis = genesis.head().e;
        let inputs = |h: u64| -> Result<Inputs> {
            let raw = read(&format!("{h}.ssz"))?;
            let r = ReplayRecord::decode_canonical(&raw)?;
            let witness = read(&format!("{h}.witness.rlp"))?;
            let header = match (r.header.kind, r.body.predicate()) {
                (1, _) => read(&format!("{h}.header.rlp"))?,
                (3, 2) => read(&format!("{h}.candidate-header.rlp"))?,
                _ => vec![],
            };
            let history = read(&format!("{h}.history.json"))
                .ok()
                .map(|b| serde_json::from_slice(&b))
                .transpose()?;
            Ok((raw, witness, header, history))
        };

        // The same replay with finality left to the caller: the evidence
        // holds no bootstrap, committee update or signature.
        let bare = |e: &serde_json::Value| {
            serde_json::json!({ "light": { "version": e["light"]["version"], "data": {
                "finalized_header": e["light"]["data"]["finalized_header"],
            } }, "header": e["header"] })
        };
        let bare_history = |h: &Option<serde_json::Value>| {
            h.as_ref()
                .map(|h| serde_json::json!({ "Evidence": bare(&h["Evidence"]) }))
        };
        let mut external = replay::RangeReplay::from_genesis(
            genesis_head(&commitments, initial.time)?,
            identity,
            None,
            authority.clone(),
            &evidence,
        )?
        .into_state()
        .with_finality(Finality::External)
        .batch(identity.protocol_version, last)?;
        let mut supplied = None;

        for h in 1..=parent {
            let (raw, witness, header, history) = inputs(h)?;
            genesis.advance(&raw, &witness, &header, &[], history.as_ref())?;
            external.advance(
                ReplayRecord::decode_canonical(&raw)?.replay_inputs(),
                &witness,
                &header,
                &[],
                bare_history(&history).as_ref(),
            )?;
            assert_eq!(external.head(), genesis.head(), "{sample}: height {h}");

            if history.is_some() {
                supplied = history;
            }
        }

        let parent_record = ReplayRecord::decode_canonical(&read(&format!("{parent}.ssz"))?)?;
        let parent_header = parent_record.header.as_ssz_bytes();
        let next = read(&format!("{}.witness.rlp", parent + 1))?;
        let sections = metis_protocol::normal::WitnessSections::decode(&next)?;
        let execution = rlp_list(sections.execution)?;

        // The execution witness of the next height carries the execution
        // header the parent names, and the state nodes its block reads.
        let execution_header = rlp_list(execution[0])?
            .into_iter()
            .find(|raw| alloy_primitives::keccak256(raw).0 == parent_record.header.execution_hash)
            .context("missing parent execution header")?;
        let nodes = rlp_list(execution[2])?
            .into_iter()
            .map(|node| {
                Ok(Bytes::from(
                    Header::decode_bytes(&mut &node[..], false)?.to_vec(),
                ))
            })
            .collect::<Result<Vec<_>>>()?;
        let version = genesis.published_auth_version();
        let open_with = |schedule: metis_protocol::ReplaySchedule<'_>,
                         header: &[u8],
                         execution_header: &[u8],
                         published: Anchor| {
            replay::open_parent(
                schedule,
                authority.clone(),
                replay::ParentEvidence {
                    header,
                    execution_header,
                    published,
                    published_auth_version: version,
                    source_frontier: sections.native_frontier,
                    origin_nodes: nodes.clone(),
                },
            )
        };
        let open = |header: &[u8], execution_header: &[u8], published: Anchor| {
            open_with(schedule, header, execution_header, published)
        };

        // What the caller trusts from outside the parent state.
        let parent_block = genesis.head().block_id;
        let parent_outbox = genesis.outbox();
        let approval = |applied: Option<[u8; 32]>| replay::ParentApproval {
            block_id: parent_block,
            chain_id: identity.chain_id,
            execution_genesis,
            outbox_domain: None,
            outbox: parent_outbox,
            applied,
        };

        // The parent has switched source but not yet projected it: its latest
        // L1Origin record is still the Genesis source.
        let rules = schedule.open_rules(parent_record.header.execution_time)?;
        let (origin, _) = replay::latest_origin(
            genesis.head().execution_root.into(),
            nodes.clone(),
            metis_protocol::addresses::L1_ORIGIN,
            rules.origin_capacity,
        )?;
        assert_ne!(genesis.published(), &initial, "{sample}");
        assert_eq!(
            origin[..4],
            [
                U256::from(initial.number),
                U256::from(initial.time),
                U256::from_be_bytes(initial.execution),
                U256::from_be_bytes(initial.state),
            ],
            "{sample}"
        );

        // A source other than the one the parent publishes is rejected.
        let mut wrong = genesis.published().clone();
        wrong.number += 1;
        assert!(
            open(&parent_header, execution_header, wrong).is_err(),
            "{sample}: wrong source accepted"
        );

        // So is an execution header other than the one the parent header
        // names, and a parent header of another network.
        let other = rlp_list(execution[0])?
            .into_iter()
            .find(|raw| *raw != execution_header);

        for other in other
            .into_iter()
            .chain([&read(&format!("{parent}.ssz"))?[..]])
        {
            assert!(
                open(&parent_header, other, genesis.published().clone()).is_err(),
                "{sample}: wrong execution header accepted"
            );
        }

        let mut foreign = parent_record.header.clone();
        foreign.network_instance_id[0] ^= 1;
        assert!(
            open(
                &foreign.as_ssz_bytes(),
                execution_header,
                genesis.published().clone()
            )
            .is_err(),
            "{sample}: foreign parent header accepted"
        );

        // What the openings give is the parent a replay from Genesis holds.
        // It has not projected its source, so only its applied root differs:
        // the execution state does not hold the root of the source it shows.
        let parent_source = genesis.published().clone();
        let reopen_parent = || open(&parent_header, execution_header, parent_source.clone());
        let opened = reopen_parent()?;
        assert!(!opened.projected(), "{sample}");
        assert_eq!(opened.head(), genesis.head(), "{sample}");

        // An opened parent is consistent with its own headers. It is the
        // caller's parent only under the BlockID the caller expects.
        let mut other = approval(None);
        other.block_id[0] ^= 1;
        assert!(reopen_parent()?.approve(other).is_err(), "{sample}");

        let (state, opening) = opened.approve(approval(None))?;
        let held = genesis.parent_state()?;
        assert_eq!(state.applied, replay::Applied::Unprojected, "{sample}");
        let replay::Applied::Root(applied) = held.applied else {
            anyhow::bail!("{sample}: a replay from Genesis lost its applied root");
        };
        assert_ne!(applied, held.published, "{sample}");
        assert_eq!(
            replay::ParentState {
                applied: held.applied,
                ..state.clone()
            },
            held,
            "{sample}"
        );

        // Inside a Batch the parent is the post of the shard sealed at it,
        // which holds the root of the applied source. A parent opened without
        // that root is not that post, and the published root is not accepted
        // in its place.
        let prior = external.seal_shard()?;
        assert_eq!(prior.post, held, "{sample}");
        let reopen_external = |applied: Option<[u8; 32]>| -> Result<replay::StateParent<'_>> {
            let (state, opening) = reopen_parent()?.approve(approval(applied))?;
            Ok(
                replay::StateParent::from_approved(schedule, state, opening)?
                    .with_finality(Finality::External),
            )
        };
        let error = reopen_external(None)?
            .resume(&prior)
            .err()
            .context("resumed a shard without its applied root")?;
        assert_eq!(error.to_string(), "disconnected State shard", "{sample}");
        assert!(reopen_external(Some(held.published)).is_err(), "{sample}");
        let mut resumed_shard = reopen_external(Some(applied))?.resume(&prior)?;

        // The same shard on the paths a Guest takes: from folds the caller
        // commits to, and with the SSZ of the inputs folded as given.
        let mut optimized =
            reopen_external(Some(applied))?.resume_at(prior.batch, prior.cumulative)?;

        // The first Batch of a version starts at a parent of the version
        // before it, whose record is read in the layout of that version.
        #[cfg(metis_test_versions)]
        {
            let v2 = metis_protocol::ProtocolVersion(2);
            let plan = metis_protocol::Schedule::new(
                identity.protocol_version,
                0,
                vec![metis_protocol::ProtocolUpgrade {
                    timestamp: parent_record.header.execution_time + 1,
                    version: v2,
                }],
            )?;
            let upgraded = metis_protocol::ReplaySchedule::from_witness(
                identity.instance,
                v2,
                metis_protocol::proof_artifact::schedule_commitment(&plan, v2)?,
                &plan,
            )?;
            let (state, opening) = open_with(
                upgraded,
                &parent_header,
                execution_header,
                genesis.published().clone(),
            )?
            .approve(approval(None))?;
            assert_eq!(
                replay::ParentState {
                    applied: held.applied,
                    ..state.clone()
                },
                held,
                "{sample}: parent before the upgrade"
            );
            replay::StateParent::from_approved(upgraded, state, opening)?.batch(v2, last)?;
        }

        let reopen = || {
            Ok::<_, anyhow::Error>(replay::ParentOpening {
                consensus: opening.consensus.clone(),
                execution: opening.execution.clone(),
                published: opening.published.clone(),
            })
        };
        let mut resumed = replay::RangeReplay::from_approved(state.clone(), reopen()?)?;
        assert_eq!(resumed.head(), genesis.head());
        let mut resumed_external = replay::StateParent::from_approved(schedule, state, opening)?
            .with_finality(Finality::External)
            .batch(identity.protocol_version, last)?;

        for h in parent + 1..=last {
            let (raw, witness, header, mut history) = inputs(h)?;
            genesis.advance(&raw, &witness, &header, &[], history.as_ref())?;

            // The pending successor is not carried across the start: its
            // History is supplied again.
            if h == parent + 1 && history.is_none() && supplied.is_some() {
                history = supplied.take();
            }

            resumed.advance(&raw, &witness, &header, &[], history.as_ref())?;

            let unsigned = ReplayRecord::decode_canonical(&raw)?.replay_inputs();
            let encoded = unsigned.as_ssz_bytes();
            let bare = bare_history(&history);

            // What the caller of the optimized path must reject, at the
            // first height: a fold or a Batch other than the ones it commits
            // to, and bytes that are not the canonical encoding. The replay
            // itself does not see the first two, and they show in the shard
            // it seals.
            if h == parent + 1 {
                let first = |batch, fold, encoded: &[u8]| -> Result<replay::StateShard> {
                    let mut replay = reopen_external(Some(applied))?.resume_at(batch, fold)?;
                    replay.advance_encoded(encoded, &witness, &header, &[], bare.as_ref())?;
                    replay.seal_shard()
                };
                let right = first(prior.batch, prior.cumulative, &encoded)?;

                let mut fold = prior.cumulative;
                fold.replay.0[0] ^= 1;
                let wrong = first(prior.batch, fold, &encoded)?;
                assert_ne!(wrong.initial, right.initial, "{sample}");
                assert_ne!(wrong.cumulative.replay, right.cumulative.replay, "{sample}");

                let mut batch = prior.batch;
                batch.parent_id.0[0] ^= 1;
                assert_ne!(first(batch, prior.cumulative, &encoded)?.batch, right.batch);

                let mut padded = encoded.clone();
                padded.push(0);
                let padded = first(prior.batch, prior.cumulative, &padded);
                assert!(
                    !padded.is_ok_and(|shard| shard.cumulative == right.cumulative),
                    "{sample}: a non-canonical encoding gave the canonical fold"
                );
            }

            for replay in [&mut external, &mut resumed_external, &mut resumed_shard] {
                replay.advance(unsigned.clone(), &witness, &header, &[], bare.as_ref())?;
                assert_eq!(replay.head(), genesis.head(), "{sample}: height {h}");
            }
            optimized.advance_encoded(&encoded, &witness, &header, &[], bare.as_ref())?;

            assert_eq!(resumed.head(), genesis.head(), "{sample}: height {h}");
            assert_eq!(resumed.outbox(), genesis.outbox(), "{sample}: height {h}");

            // At every shard boundary the resumed shard and the optimized
            // one hold what the replay that never stopped holds: the post
            // state, the History Facts and both cumulative commitments.
            let ordinary = external.seal_shard()?;
            assert_eq!(
                ordinary.post,
                genesis.parent_state()?,
                "{sample}: height {h}"
            );

            for (name, shard) in [
                ("resumed", resumed_shard.seal_shard()?),
                ("optimized", optimized.seal_shard()?),
            ] {
                assert_eq!(shard.post, ordinary.post, "{sample}: {name} at {h}");
                assert_eq!(shard.facts, ordinary.facts, "{sample}: {name} at {h}");
                assert_eq!(
                    (shard.batch, shard.initial, shard.cumulative),
                    (ordinary.batch, ordinary.initial, ordinary.cumulative),
                    "{sample}: {name} at {h}"
                );
            }
        }

        // Every replay ends at the same parent for the next height.
        let end = genesis.parent_state()?;
        assert_eq!(resumed.parent_state()?, end, "{sample}");
        assert_eq!(resumed_external.seal_shard()?.post, end, "{sample}");
    }

    Ok(())
}
