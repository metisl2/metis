use alloy_primitives::hex;
use metis_da_blob::{BLOB_BYTES, SEGMENT_CONTEXT_BYTES, pair, segment_public_values};

#[test]
fn published_segment_and_pair_match_go_blobs() -> anyhow::Result<()> {
    let blob = include_bytes!("../../../spec/testvectors/da/segment/blob.bin");
    let expected = include_bytes!("../../../spec/testvectors/da/segment/public.bin");
    let v: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/segment/manifest.json"
    ))?;
    let m: metis_da_blob::manifest::BatchManifest = serde_json::from_value(v["Manifest"].clone())?;
    assert_eq!(&expected[..32], m.network_instance_id.as_slice());
    assert_eq!(&expected[64..96], m.id().as_slice());
    let plan = metis_protocol::Schedule::new(metis_protocol::ProtocolVersion::V1, 0, vec![])?;
    let inputs: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/settlement-config.json"
    ))?;
    let schedule = metis_protocol::ReplaySchedule::from_witness(
        m.network_instance_id,
        metis_protocol::ProtocolVersion::V1,
        serde_json::from_value(inputs["prefixes"][0]["scheduleCommitment"].clone())?,
        &plan,
    )?;
    assert_eq!(
        segment_public_values(schedule, &expected[..SEGMENT_CONTEXT_BYTES], &m, blob)?,
        expected
    );

    let mut suffixed = *blob;
    let mut context = expected[..SEGMENT_CONTEXT_BYTES].to_vec();
    context[0] ^= 1;
    assert!(segment_public_values(schedule, &context, &m, blob).is_err());
    context[0] ^= 1;
    for i in [64, 96, 100] {
        context[i] ^= 1;
        assert!(segment_public_values(schedule, &context, &m, blob).is_err());
        context[i] ^= 1;
    }
    let extent = u32::from_be_bytes(context[132..].try_into()?);
    let offset = usize::try_from(extent)?;
    suffixed[offset / 31 * 32 + offset % 31 + 1] = 1;
    context[132..].copy_from_slice(&(extent + 1).to_be_bytes());
    let hash = metis_da_blob::blob_versioned_hash(&suffixed)?;
    context[100..132].copy_from_slice(hash.as_slice());
    let mut republished = m.clone();
    republished.blob_hashes_root = metis_da_blob::manifest::blob_hash_root(&[hash]);
    republished.encoded_length += 1;
    context[64..96].copy_from_slice(republished.id().as_slice());
    assert!(segment_public_values(schedule, &context, &republished, &suffixed).is_err());

    let bytes = include_bytes!("../../../spec/testvectors/da/pair/blob.bin");
    let expected = include_bytes!("../../../spec/testvectors/da/pair/public.bin");
    let (chunks, _) = bytes.as_chunks::<BLOB_BYTES>();
    assert_eq!(
        pair::public_values(
            schedule,
            &expected[..pair::CONTEXT_BYTES],
            &serde_json::from_str(include_str!(
                "../../../spec/testvectors/da/pair/manifest.json"
            ))?,
            chunks.try_into()?
        )?,
        expected
    );
    Ok(())
}

#[test]
fn zstd_and_plain_record_share_replay_commitment() -> anyhow::Result<()> {
    use alloy_primitives::B256;
    use metis_da_blob::manifest::{BatchManifest, ReplayAccumulator};
    let v: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/segment/manifest.json"
    ))?;
    let m: BatchManifest = serde_json::from_value(v["Manifest"].clone())?;
    let hashes: Vec<B256> = serde_json::from_value(v["BlobVersionedHashes"].clone())?;
    let hash = |name: &str| -> B256 { v[name].as_str().unwrap().parse().unwrap() };
    let raw = include_bytes!("../../../spec/testvectors/normal.ssz");
    let mut reader = ReplayAccumulator::new(&m)?;
    reader.push(raw)?;
    assert_eq!(reader.finish()?, m.replay_commitment);
    let blob = include_bytes!("../../../spec/testvectors/da/segment/blob.bin");
    use metis_protocol::normal::ReplayRecord;
    use ssz::{Decode, Encode};
    let signed = ReplayRecord::from_ssz_bytes(raw).unwrap();
    let unsigned = signed.replay_inputs().as_ssz_bytes();
    let expanded_bytes = 4 + 4 + 4 + unsigned.len();
    let actual = m.bind_replay(
        hash("Batch"),
        (&hashes, std::slice::from_ref(blob)),
        expanded_bytes,
        |record| {
            assert_eq!(record.as_ssz_bytes(), unsigned);
            Ok(())
        },
    )?;
    assert_eq!(actual, m.statement());
    let error = m
        .bind_replay(
            hash("Batch"),
            (&hashes, std::slice::from_ref(blob)),
            expanded_bytes - 1,
            |_| anyhow::bail!("visited record outside budget"),
        )
        .unwrap_err();
    assert_eq!(error.to_string(), "batch raw byte budget exceeded");
    let mut tampered = signed;
    tampered.selection.signed_time += 1;
    assert!(tampered.replay_inputs().verify_body_commitments().is_err());
    Ok(())
}

#[test]
fn maximum_signed_record_matches_geth_blobs() -> anyhow::Result<()> {
    use alloy_primitives::B256;
    use metis_da_blob::{CAPACITY, manifest::BatchManifest};
    use serde_json::Value;
    let dir = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors");
    let archive = std::process::Command::new("gzip")
        .arg("-dc")
        .arg(dir.join("requests/TestMaximumEvidenceRecord.json.gz"))
        .output()?;
    anyhow::ensure!(archive.status.success(), "could not read signed history");
    let history: Value = serde_json::from_slice(&archive.stdout)?;
    let vector: Value =
        serde_json::from_slice(&std::fs::read(dir.join("da/maximum-record-blobs.json"))?)?;
    let hash = |v: &Value| -> B256 { v.as_str().unwrap().parse().unwrap() };
    let manifest: BatchManifest = serde_json::from_value(vector["Manifest"].clone())?;
    let hashes: Vec<B256> = serde_json::from_value(vector["BlobVersionedHashes"].clone())?;
    let reframed_hashes: Vec<B256> =
        serde_json::from_value(vector["ReframedBlobVersionedHashes"].clone())?;
    let mut stream = Vec::new();
    let mut raw_bytes = 0;
    let mut merged_body = Vec::new();
    let mut keys = std::collections::BTreeMap::new();
    let mut unrelated_signer = None;
    use ssz::{Decode, Encode};
    for step in history["Steps"].as_array().unwrap() {
        let record = hex::decode(step["Record"].as_str().unwrap().strip_prefix("0x").unwrap())?;
        let signed = metis_protocol::normal::ReplayRecord::from_ssz_bytes(&record).unwrap();
        if unrelated_signer.is_none() {
            unrelated_signer = signed.signer_keys.first().map(|key| {
                (
                    key.id(signed.open.network_instance_id),
                    key.algorithm,
                    key.public_key.to_vec(),
                )
            });
        }
        if signed.header.kind == 1 {
            for witness in signed.key_reveal_witnesses.iter() {
                keys.insert(
                    witness.reveal.key_id,
                    (witness.reveal.algorithm, witness.public_key.to_vec()),
                );
            }
        }
        let record = signed.replay_inputs().as_ssz_bytes();
        let length = (record.len() + 4) as u64;
        stream.extend_from_slice(&0u16.to_le_bytes());
        stream.extend_from_slice(&1u32.to_le_bytes());
        stream.extend_from_slice(&length.to_le_bytes());
        stream.extend_from_slice(&length.to_le_bytes());
        stream.extend_from_slice(&(record.len() as u32).to_le_bytes());
        stream.extend_from_slice(&record);
        merged_body.extend_from_slice(&stream[stream.len() - length as usize..]);
        raw_bytes += length as usize;
    }
    let pack = |stream: &[u8]| -> Vec<[u8; BLOB_BYTES]> {
        stream
            .chunks(CAPACITY)
            .map(|chunk| {
                let mut blob = [0; BLOB_BYTES];
                for (field, data) in blob
                    .as_chunks_mut::<32>()
                    .0
                    .iter_mut()
                    .zip(chunk.chunks(31))
                {
                    field[1..1 + data.len()].copy_from_slice(data);
                }
                blob
            })
            .collect()
    };
    let mut dictionary = (keys.len() as u32).to_le_bytes().to_vec();
    for (id, (alg, key)) in &keys {
        dictionary.extend(alg.to_le_bytes());
        dictionary.extend(id);
        dictionary.extend((key.len() as u32).to_le_bytes());
        dictionary.extend(key);
    }
    let frame = |segments: &[u8]| {
        [
            &(segments.len() as u32).to_le_bytes()[..],
            segments,
            &dictionary,
        ]
        .concat()
    };
    let expanded_bytes = 4 + raw_bytes + dictionary.len();
    let key_refs = keys
        .iter()
        .map(|(id, (alg, key))| (*id, (*alg, key.as_slice())))
        .collect();
    let segments = stream;
    let stream = frame(&segments);
    use metis_da_blob::manifest::{encode_proven_stream, visit_proven_stream};
    assert_eq!(encode_proven_stream(&segments, &key_refs)?, stream);
    assert_eq!(
        visit_proven_stream(&stream, expanded_bytes, |_| Ok(()))?,
        key_refs
    );
    if std::env::var_os("METIS_MEASURE_DICTIONARY").is_some() {
        let iterations = 100;
        let start = std::time::Instant::now();
        for _ in 0..iterations {
            let decoded =
                visit_proven_stream(std::hint::black_box(&stream), expanded_bytes, |_| Ok(()))?;
            std::hint::black_box(decoded);
        }
        eprintln!(
            "NONE bytes={} expanded={} keys={} mean_decode_us={:.1}",
            stream.len(),
            expanded_bytes,
            keys.len(),
            start.elapsed().as_secs_f64() * 1e6 / f64::from(iterations)
        );
    }
    assert_eq!(
        stream.len(),
        manifest.encoded_length as usize,
        "original byte stream"
    );
    let dictionary_start = stream.len() - dictionary.len();
    let entry_size = 38 + 1952;
    assert_eq!(dictionary.len(), 4 + 14 * entry_size);
    for offset in [0, 4, 4 + 2, 4 + 34, 4 + 38] {
        let mut replaced = stream.clone();
        replaced[dictionary_start + offset] ^= 1;
        assert!(
            metis_da_blob::manifest::visit_proven_stream(&replaced, expanded_bytes, |_| Ok(()))
                .is_err()
        );
    }
    let mut duplicate = stream.clone();
    duplicate.copy_within(
        dictionary_start + 4..dictionary_start + 4 + entry_size,
        dictionary_start + 4 + entry_size,
    );
    assert!(
        metis_da_blob::manifest::visit_proven_stream(&duplicate, expanded_bytes, |_| Ok(()))
            .is_err()
    );
    let mut missing = key_refs.clone();
    missing.pop_first();
    assert_eq!(
        encode_proven_stream(&segments, &missing)
            .unwrap_err()
            .to_string(),
        "missing public key dictionary entry"
    );
    let (id, algorithm, key) = unrelated_signer.unwrap();
    let mut extra = key_refs.clone();
    assert!(extra.insert(id, (algorithm, &key)).is_none());
    assert_eq!(
        encode_proven_stream(&segments, &extra)
            .unwrap_err()
            .to_string(),
        "unreferenced dictionary entry"
    );
    let mut reversed = stream.clone();
    reversed[dictionary_start + 4..dictionary_start + 4 + 2 * entry_size].rotate_left(entry_size);
    assert_eq!(
        visit_proven_stream(&reversed, expanded_bytes, |_| Ok(()))
            .unwrap_err()
            .to_string(),
        "invalid dictionary entry"
    );
    let blobs = pack(&stream);
    let id = hash(&vector["Batch"]);
    let expected = manifest.statement();
    assert_eq!(
        manifest.bind_replay(id, (&hashes, &blobs), expanded_bytes, |_| Ok(()))?,
        expected
    );
    // The Guest uses the frozen V1 prefix for the 14 NORMAL key openings
    // and must authenticate the same full Blobs as the native client.
    let v1 = metis_protocol::ProtocolVersion::V1;
    let plan = metis_protocol::Schedule::new(v1, 0, vec![])?;
    let configs: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/settlement-config.json"
    ))?;
    let witness = metis_protocol::ReplaySchedule::from_witness(
        manifest.network_instance_id,
        v1,
        hash(&configs["prefixes"][0]["scheduleCommitment"]),
        &plan,
    )?;
    assert_eq!(
        manifest.bind_replay_with(witness, id, (&hashes, &blobs), expanded_bytes, |_| Ok(()))?,
        expected
    );
    assert!(
        manifest
            .bind_replay(id, (&hashes, &blobs), expanded_bytes - 1, |_| Ok(()))
            .is_err()
    );
    let alternate: BatchManifest = serde_json::from_value(vector["ReframedManifest"].clone())?;
    let mut joined = Vec::new();
    joined.extend_from_slice(&0u16.to_le_bytes());
    joined.extend_from_slice(&4u32.to_le_bytes());
    joined.extend_from_slice(&(raw_bytes as u64).to_le_bytes());
    joined.extend_from_slice(&(raw_bytes as u64).to_le_bytes());
    joined.extend(merged_body);
    assert_eq!(
        frame(&joined).len(),
        alternate.encoded_length as usize,
        "reframed byte stream"
    );
    assert_ne!(alternate.id(), id);
    assert_eq!(alternate.replay_commitment, manifest.replay_commitment);
    alternate.bind_replay(
        alternate.id(),
        (&reframed_hashes, &pack(&frame(&joined))),
        expanded_bytes,
        |_| Ok(()),
    )?;
    let mut changed_bytes = stream.clone();
    changed_bytes[stream.len() / 2] ^= 1;
    let tampered = pack(&changed_bytes);
    let err = manifest
        .bind_replay(id, (&hashes, &tampered), expanded_bytes, |_| {
            anyhow::bail!("visited record before Blob authentication")
        })
        .unwrap_err();
    assert!(err.to_string().contains("Blob KZG commitment"), "{err}");
    // Even a coherently republished stream with new commitments and a new
    // BatchID must reproduce the announced replay and terminal identities.
    let new_hashes: Vec<_> = tampered
        .iter()
        .map(metis_da_blob::blob_versioned_hash)
        .collect::<anyhow::Result<_>>()?;
    let changed = BatchManifest {
        blob_hashes_root: metis_da_blob::manifest::blob_hash_root(&new_hashes),
        ..manifest.clone()
    };
    let err = changed
        .bind_replay(
            changed.id(),
            (&new_hashes, &tampered),
            expanded_bytes,
            |_| Ok(()),
        )
        .unwrap_err();
    assert!(
        err.to_string()
            .contains("batch replay commitment or terminal identity"),
        "{err}"
    );
    let mut swapped = blobs.clone();
    swapped.swap(0, 1);
    assert!(
        manifest
            .bind_replay(id, (&hashes, &swapped), expanded_bytes, |_| Ok(()))
            .is_err()
    );
    assert!(
        manifest
            .bind_replay(id, (&hashes, &blobs[1..]), expanded_bytes, |_| Ok(()))
            .is_err()
    );
    for field in [
        "replay",
        "tail",
        "range",
        "auth",
        "parent",
        "position",
        "start time",
        "end time",
        "codec",
    ] {
        let mut changed = manifest.clone();
        match field {
            "replay" => changed.replay_commitment = B256::ZERO,
            "tail" => changed.last_block_id = B256::ZERO,
            "range" => changed.end_height += 1,
            "start time" => changed.start_execution_time -= 1,
            "end time" => changed.end_execution_time += 1,
            "codec" => changed.da_codec_version = metis_protocol::DACodecVersion(2),
            "auth" => changed.auth_list_commitment = B256::ZERO,
            "parent" => changed.parent_block_id = B256::ZERO,
            _ => {
                let mut reordered = hashes.clone();
                reordered.swap(0, 1);
                changed.blob_hashes_root = metis_da_blob::manifest::blob_hash_root(&reordered);
            }
        }
        assert_ne!(changed.id(), id);
        assert!(
            changed
                .bind_replay(id, (&hashes, &blobs), expanded_bytes, |_| Ok(()))
                .is_err()
        );
        let result =
            changed.bind_replay(changed.id(), (&hashes, &blobs), expanded_bytes, |_| Ok(()));
        assert!(result.is_err());
    }
    Ok(())
}

#[test]
fn expanded_batch_limit_across_segments() -> anyhow::Result<()> {
    use metis_da_blob::manifest::visit_proven_stream;
    use ssz::Encode;

    let exact = include_bytes!("../../../spec/testvectors/da/segment/expanded-limit.bin");
    let overflow = include_bytes!("../../../spec/testvectors/da/segment/expanded-overflow.bin");
    // Account independently for both outer words and each record's length.
    let mut expanded = 8;
    let mut heights = 0;
    visit_proven_stream(exact, usize::MAX, |record| {
        expanded += 4 + record.ssz_bytes_len();
        heights += 1;
        Ok(())
    })?;
    assert_eq!((heights, expanded), (16, 31 << 20));
    let err = visit_proven_stream(overflow, usize::MAX, |_| Ok(())).unwrap_err();
    assert_eq!(err.to_string(), "batch raw byte budget exceeded");
    Ok(())
}

#[test]
fn ordered_blob_merkle_root() -> anyhow::Result<()> {
    use alloy_primitives::{B256, keccak256};
    use alloy_sol_types::SolValue;
    use metis_da_blob::manifest::blob_hash_root;
    #[derive(serde::Deserialize)]
    struct Vector {
        hashes: Vec<B256>,
        boundaries: Vec<Boundary>,
        #[serde(flatten)]
        range: Boundary,
    }
    #[derive(serde::Deserialize)]
    struct Boundary {
        #[serde(default)]
        total: usize,
        root: B256,
        offset: usize,
        count: usize,
        proof: Vec<B256>,
    }
    let v: Vector = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/merkle-range.json"
    ))?;
    let leaf = keccak256(b"METIS_BLOB_LEAF_V1");
    let node = keccak256(b"METIS_BLOB_NODE_V1");
    for range in std::iter::once(v.range).chain(v.boundaries) {
        let total = if range.total == 0 {
            v.hashes.len()
        } else {
            range.total
        };
        let hashes: Vec<_> = (0..total).map(|i| v.hashes[i % 63]).collect();
        assert_eq!(blob_hash_root(&hashes), range.root);

        // Decompose the two disjoint real intervals into maximal aligned
        // subtrees, independent of the depth-first verifier traversal.
        let mut proof = Vec::new();
        for (mut start, end) in [(0, range.offset), (range.offset + range.count, total)] {
            while start < end {
                let size = 1 << (end - start).ilog2().min(start.trailing_zeros());
                let mut roots: Vec<_> = (start..start + size)
                    .map(|i| keccak256((leaf, i as u32, hashes[i]).abi_encode_params()))
                    .collect();
                while roots.len() > 1 {
                    roots = roots
                        .as_chunks::<2>()
                        .0
                        .iter()
                        .map(|pair| keccak256((node, pair[0], pair[1]).abi_encode_params()))
                        .collect();
                }
                proof.push(roots[0]);
                start += size;
            }
        }
        assert_eq!(proof, range.proof);
    }
    Ok(())
}

#[test]
fn current_range_matches_native_blob_and_solidity_record() -> anyhow::Result<()> {
    check_single_blob_range(
        include_str!("../../../spec/testvectors/da/current-range.json"),
        false,
    )
}

#[test]
fn accepted_range_matches_native_blob_and_solidity_record() -> anyhow::Result<()> {
    check_single_blob_range(
        include_str!("../../../spec/testvectors/da/accepted-range.json"),
        true,
    )
}

fn check_single_blob_range(json: &str, on_chain: bool) -> anyhow::Result<()> {
    use alloy_primitives::B256;
    use alloy_sol_types::SolValue;
    use metis_da_blob::{
        manifest::BatchManifest,
        settlement::{SettlementPublicValues, acceptRangeCall, batch_commitment},
    };
    let vector: serde_json::Value = serde_json::from_str(json)?;
    let bytes = |key: &str| hex::decode(vector[key].as_str().unwrap().trim_start_matches("0x"));
    let hash = |key: &str| vector[key].as_str().unwrap().parse::<B256>();
    let manifest_bytes = bytes("manifest")?;
    let manifest = BatchManifest::decode(&manifest_bytes)?;
    assert_eq!(manifest_bytes.len(), 256);
    assert_eq!(manifest.abi_encode(), manifest_bytes);
    assert_eq!(manifest.id(), hash("batchID")?);
    let raw = bytes("publicValues")?;
    let values = SettlementPublicValues::decode(&raw)?;
    assert_eq!(raw.len(), 896);
    let mut old = raw.clone();
    old.drain(96..128);
    assert_eq!(old.len(), 864);
    assert!(SettlementPublicValues::decode(&old).is_err());
    assert_eq!(values.proofConfigHash.as_slice(), &raw[64..96]);
    assert_eq!(values.scheduleCommitment.as_slice(), &raw[96..128]);
    assert_eq!(values.parent.abi_encode(), &raw[256..576]);
    assert_eq!(values.post.abi_encode(), &raw[576..]);
    let record = values.record().abi_encode();
    assert_eq!(record.len(), 384);
    assert_eq!(&record[32..64], &raw[64..96]);
    assert!(SettlementPublicValues::decode(&raw[1..]).is_err());
    let mut malformed = raw.clone();
    malformed.push(0);
    assert!(SettlementPublicValues::decode(&malformed).is_err());
    malformed.pop();
    malformed[8 * 32] = 1; // Nonzero high padding in the parent height.
    assert!(SettlementPublicValues::decode(&malformed).is_err());
    assert_eq!(values.abi_encode(), raw);
    assert_eq!(values.batchCommitment, batch_commitment(&[manifest.id()])?);
    assert_ne!(values.batchCommitment, manifest.id());
    assert_eq!(values.batchCommitment, hash("batchCommitment")?);
    assert_eq!(values.batchCommitment.as_slice(), &record[..32]);
    assert_eq!(
        values.rangePublicationCommitment,
        hash("rangePublicationCommitment")?
    );
    let claim = values.claim(std::slice::from_ref(&manifest))?;
    assert_eq!(claim.range, hash("range")?);
    assert_eq!(claim.batches, [manifest.id()]);
    assert_eq!(values.network, manifest.network_instance_id);
    assert_eq!(values.parent.consensusBlockID, manifest.parent_block_id);
    assert_eq!(values.post.consensusBlockID, manifest.last_block_id);
    assert_eq!(values.parent.consensusHeight + 1, manifest.start_height);
    assert_eq!(values.post.consensusHeight, manifest.end_height);
    assert_eq!(
        (
            manifest.start_height,
            manifest.end_height,
            values.post.executionHeight
        ),
        (1, 2, 1)
    );
    assert_eq!(values.replayCommitment, manifest.replay_commitment);
    assert_eq!(values.replayCommitment, hash("replayCommitment")?);
    let mut blob = [0u8; BLOB_BYTES];
    for (src, word) in bytes("stream")?
        .chunks(31)
        .zip(blob.as_chunks_mut::<32>().0)
    {
        word[1..1 + src.len()].copy_from_slice(src);
    }
    let hashes: Vec<B256> = serde_json::from_value(vector["blobVersionedHashes"].clone())?;
    let result = manifest.bind_replay(
        manifest.id(),
        (&hashes, &[blob]),
        metis_da_blob::manifest::MAX_BATCH_BYTES,
        |_| Ok(()),
    )?;
    assert_eq!(result, manifest.statement());
    if on_chain {
        use alloy_sol_types::SolCall;
        use metis_da_blob::settlement::{HistoryCheckpoint, HistoryRoute};
        let checkpoint: HistoryCheckpoint =
            serde_json::from_value(vector["historyCheckpoint"].clone())?;
        checkpoint.verify(
            &HistoryRoute {
                genesis_hash: checkpoint.network,
                history_instance: checkpoint.instance,
            },
            values.historyCheckpointID,
            serde_json::from_value(vector["registeredHistoryVersion"].clone())?,
        )?;
        let call = acceptRangeCall {
            proofConfigHash: values.proofConfigHash,
            claim,
            proof: alloy_primitives::keccak256(&raw).to_vec().into(),
        };
        assert_eq!(call.abi_encode(), bytes("calldata")?);
    }
    assert_eq!(values.accepted_id(), hash("acceptedID")?);
    Ok(())
}

#[test]
fn backlog_ranges_bind_five_signed_records() -> anyhow::Result<()> {
    use alloy_primitives::B256;
    use metis_da_blob::manifest::{BatchManifest, ReplayAccumulator};
    use serde_json::Value;

    let dir = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors");
    let archive = std::process::Command::new("gzip")
        .arg("-dc")
        .arg(dir.join("requests/TestHubBacklogAcrossConsensusOnlyResults.json.gz"))
        .output()?;
    anyhow::ensure!(
        archive.status.success(),
        "could not read signed backlog history"
    );
    let history: Value = serde_json::from_slice(&archive.stdout)?;
    let fixture: Value =
        serde_json::from_slice(&std::fs::read(dir.join("da/backlog-ranges.json"))?)?;
    let mut parent: B256 = history["Genesis"]["GenesisBlockID"]
        .as_str()
        .unwrap()
        .parse()?;
    let ranges = fixture["Ranges"].as_array().unwrap();
    assert_eq!(ranges.len(), 3);
    assert_eq!(fixture["Schedule"]["initialProtocolVersion"], 1);
    assert!(
        fixture["Schedule"]["upgrades"]
            .as_array()
            .unwrap()
            .is_empty()
    );
    for (range, (first, last)) in ranges.iter().zip([(1, 1), (2, 2), (3, 5)]) {
        use metis_protocol::normal::ReplayRecord;
        let manifest = BatchManifest::decode(&hex::decode(range["Manifest"].as_str().unwrap())?)?;
        assert_eq!(
            (
                manifest.start_height,
                manifest.end_height,
                manifest.parent_block_id
            ),
            (first, last, parent)
        );
        assert_eq!(manifest.abi_encode().len(), 256);
        let mut replay = ReplayAccumulator::new(&manifest)?;
        for h in first..=last {
            let record = hex::decode(
                history["Steps"][(h - 1) as usize]["Record"]
                    .as_str()
                    .unwrap(),
            )?;
            let signed = ReplayRecord::decode_canonical(&record)?;
            assert_eq!(
                signed.open.protocol_version,
                metis_protocol::ProtocolVersion::V1
            );
            if h == first {
                assert_eq!(manifest.start_execution_time, signed.open.execution_time);
            }
            if h == last {
                assert_eq!(manifest.end_execution_time, signed.open.execution_time);
            }
            if h == 4 {
                use tree_hash::TreeHash;
                let mut changed = signed.replay_inputs();
                changed.open.protocol_version.0 = 2;
                changed.body.open_root = changed.open.tree_hash_root().0;
                changed.header.body_root = changed.body.root();
                assert_eq!(
                    replay.push_replay(&changed).unwrap_err().to_string(),
                    "invalid execution time or protocol version"
                );
                let mut forged = signed.replay_inputs();
                forged.header.execution_time += 1;
                assert!(replay.push_replay(&forged).is_err());
            }
            replay.push(&record)?;
        }
        assert_eq!(replay.finish()?, manifest.replay_commitment);
        parent = manifest.last_block_id;
    }
    Ok(())
}

#[test]
fn proven_replay_stream_rejects_authentication_suffix_and_over_budget() -> anyhow::Result<()> {
    use alloy_primitives::{B256, keccak256};
    use metis_da_blob::manifest::{BatchManifest, ReplayAccumulator, visit_proven_stream};
    use serde_json::Value;

    let vector: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/proven-stream.json"
    ))?;
    let fixture: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/current-range.json"
    ))?;
    assert_eq!(vector["source"], "current-range.json");
    let raw = hex::decode(fixture["stream"].as_str().unwrap())?;
    let size = usize::try_from(vector["encodedBytes"].as_u64().unwrap())?;
    let expanded = usize::try_from(vector["expandedBytes"].as_u64().unwrap())?;
    let stream = &raw[..size];
    let digest: B256 = serde_json::from_value(vector["streamKeccak256"].clone())?;
    assert_eq!(keccak256(stream), digest);
    let manifest = BatchManifest::decode(&hex::decode(fixture["manifest"].as_str().unwrap())?)?;
    let mut replay = ReplayAccumulator::new(&manifest)?;
    let mut heights = Vec::new();
    visit_proven_stream(stream, expanded, |record| {
        replay.push_replay(&record)?;
        heights.push(record.header.height);
        Ok(())
    })?;
    assert_eq!(replay.finish()?, manifest.replay_commitment);
    assert_eq!(heights, [1, 2]);
    assert_eq!(
        heights.len() as u64,
        vector["recordCount"].as_u64().unwrap()
    );

    for invalid in [&stream[..stream.len() - 1], &[0; 4], &[]] {
        assert!(visit_proven_stream(invalid, expanded, |_| Ok(())).is_err());
    }
    let mut extended = stream.to_vec();
    extended.push(1);
    let size = u32::try_from(extended.len() - 4)?;
    extended[..4].copy_from_slice(&size.to_le_bytes());
    assert!(visit_proven_stream(&extended, expanded, |_| Ok(())).is_err());
    let err = visit_proven_stream(stream, expanded - 1, |_| {
        panic!("visited over-budget segment")
    })
    .unwrap_err();
    assert_eq!(err.to_string(), "batch raw byte budget exceeded");
    Ok(())
}
