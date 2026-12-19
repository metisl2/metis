use alloy_primitives::hex;
use metis_da_blob::{BLOB_BYTES, SEGMENT_CONTEXT_BYTES, pair, segment_public_values};

#[test]
fn published_segment_and_pair_match_go_openings() -> anyhow::Result<()> {
    let blob = include_bytes!("../../../spec/testvectors/da/segment/blob.bin");
    let expected = include_bytes!("../../../spec/testvectors/da/segment/public.bin");
    assert_eq!(
        segment_public_values(&expected[..SEGMENT_CONTEXT_BYTES], blob)?,
        expected
    );

    let mut suffixed = *blob;
    let mut context = expected[..SEGMENT_CONTEXT_BYTES].to_vec();
    let extent = u32::from_be_bytes(context[132..].try_into()?);
    let offset = usize::try_from(extent)?;
    suffixed[offset / 31 * 32 + offset % 31 + 1] = 1;
    context[132..].copy_from_slice(&(extent + 1).to_be_bytes());
    assert!(segment_public_values(&context, &suffixed).is_err());

    let bytes = include_bytes!("../../../spec/testvectors/da/pair/blob.bin");
    let expected = include_bytes!("../../../spec/testvectors/da/pair/public.bin");
    let (chunks, _) = bytes.as_chunks::<BLOB_BYTES>();
    let profile: serde_json::Value =
        serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
    let domain: alloy_primitives::B256 = serde_json::from_value(profile["BlockIDDomain"].clone())?;
    assert_eq!(
        pair::public_values(
            &expected[..pair::CONTEXT_BYTES],
            &serde_json::from_str(include_str!(
                "../../../spec/testvectors/da/pair/manifest.json"
            ))?,
            metis_protocol::BlockIDDomain(metis_protocol::Hash(domain.0)),
            chunks.try_into()?
        )?,
        expected
    );
    Ok(())
}

#[test]
fn single_blob_can_expand_beyond_blob_capacity() -> anyhow::Result<()> {
    use metis_da_blob::CAPACITY;
    use metis_protocol::normal::ReplayRecord;
    use ruzstd::encoding::{CompressionLevel, compress_to_vec};
    use ssz::{Decode, Encode};
    let signed =
        ReplayRecord::from_ssz_bytes(include_bytes!("../../../spec/testvectors/normal.ssz"))
            .unwrap();
    let record = signed.replay_inputs().as_ssz_bytes();
    let framed = [&u32::try_from(record.len())?.to_le_bytes()[..], &record].concat();
    let count = CAPACITY / framed.len() + 1;
    let raw = framed.repeat(count);
    let compressed = compress_to_vec(raw.as_slice(), CompressionLevel::Fastest);
    let mut segments = Vec::new();
    segments.extend(1u16.to_le_bytes());
    segments.extend(u32::try_from(count)?.to_le_bytes());
    segments.extend(u64::try_from(raw.len())?.to_le_bytes());
    segments.extend(u64::try_from(compressed.len())?.to_le_bytes());
    segments.extend(compressed);
    let stream = metis_da_blob::manifest::encode_proven_stream(&segments, &Default::default())?;
    assert!(raw.len() > CAPACITY && stream.len() <= CAPACITY);
    let mut blob = [0; BLOB_BYTES];
    for (field, bytes) in blob
        .as_chunks_mut::<32>()
        .0
        .iter_mut()
        .zip(stream.chunks(31))
    {
        field[1..1 + bytes.len()].copy_from_slice(bytes);
    }
    let mut context = [0; SEGMENT_CONTEXT_BYTES];
    context[132..].copy_from_slice(&u32::try_from(stream.len())?.to_be_bytes());
    let public = segment_public_values(&context, &blob)?;
    assert_eq!(
        &public[public.len() - 32..],
        alloy_primitives::keccak256(raw).as_slice()
    );
    Ok(())
}

#[test]
fn zstd_and_plain_record_share_replay_commitment() -> anyhow::Result<()> {
    use alloy_primitives::B256;
    use metis_da_blob::manifest::{BatchManifest, ReplayAccumulator};
    use metis_protocol::{BlockIDDomain, Hash};
    let v: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/segment/manifest.json"
    ))?;
    let m: BatchManifest = serde_json::from_value(v["Manifest"].clone())?;
    let hashes: Vec<B256> = serde_json::from_value(v["BlobVersionedHashes"].clone())?;
    let hash = |name: &str| -> B256 { v[name].as_str().unwrap().parse().unwrap() };
    let domain = BlockIDDomain(Hash(hash("BlockDomain").0));
    let raw = include_bytes!("../../../spec/testvectors/normal.ssz");
    let mut reader = ReplayAccumulator::new(&m, domain)?;
    reader.push(raw)?;
    assert_eq!(reader.finish()?, m.replayCommitment);
    let blob = include_bytes!("../../../spec/testvectors/da/segment/blob.bin");
    use metis_protocol::normal::ReplayRecord;
    use ssz::{Decode, Encode};
    let signed = ReplayRecord::from_ssz_bytes(raw).unwrap();
    let unsigned = signed.replay_inputs().as_ssz_bytes();
    let expanded_bytes = 4 + 4 + 4 + unsigned.len();
    let actual = m.bind_replay(
        hash("Batch"),
        hash("Settlement"),
        domain,
        (&hashes, std::slice::from_ref(blob)),
        expanded_bytes,
        |record| {
            assert_eq!(record.as_ssz_bytes(), unsigned);
            Ok(())
        },
    )?;
    assert_eq!(actual, [(hash("Point"), hash("Claim"))]);
    let error = m
        .bind_replay(
            hash("Batch"),
            hash("Settlement"),
            domain,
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
fn maximum_signed_record_matches_geth_openings() -> anyhow::Result<()> {
    use alloy_primitives::B256;
    use metis_da_blob::{CAPACITY, manifest::BatchManifest};
    use metis_protocol::{BlockIDDomain, Hash};
    use serde_json::Value;
    let dir = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors");
    let archive = std::process::Command::new("gzip")
        .arg("-dc")
        .arg(dir.join("requests/TestMaximumEvidenceRecord.json.gz"))
        .output()?;
    anyhow::ensure!(archive.status.success(), "could not read signed history");
    let history: Value = serde_json::from_slice(&archive.stdout)?;
    let vector: Value =
        serde_json::from_slice(&std::fs::read(dir.join("da/maximum-record-openings.json"))?)?;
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
                    key.id(signed.open.instance),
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
        manifest.encodedLength as usize,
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
    let settlement = hash(&vector["Settlement"]);
    let domain = BlockIDDomain(Hash(hash(&vector["BlockDomain"]).0));
    let expected: Vec<_> = vector["Openings"]
        .as_array()
        .unwrap()
        .iter()
        .map(|v| (hash(&v[1]), hash(&v[2])))
        .collect();
    assert_eq!(
        manifest.bind_replay(
            id,
            settlement,
            domain,
            (&hashes, &blobs),
            expanded_bytes,
            |_| Ok(())
        )?,
        expected
    );
    assert!(
        manifest
            .bind_replay(
                id,
                settlement,
                domain,
                (&hashes, &blobs),
                expanded_bytes - 1,
                |_| Ok(())
            )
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
        alternate.encodedLength as usize,
        "reframed byte stream"
    );
    assert_ne!(alternate.id(), id);
    assert_eq!(alternate.replayCommitment, manifest.replayCommitment);
    alternate.bind_replay(
        alternate.id(),
        settlement,
        domain,
        (&reframed_hashes, &pack(&frame(&joined))),
        expanded_bytes,
        |_| Ok(()),
    )?;
    let mut changed_bytes = stream.clone();
    changed_bytes[stream.len() / 2] ^= 1;
    let err = manifest
        .bind_replay(
            id,
            settlement,
            domain,
            (&hashes, &pack(&changed_bytes)),
            expanded_bytes,
            |_| Ok(()),
        )
        .unwrap_err();
    assert!(
        err.to_string()
            .contains("batch replay commitment or terminal identity"),
        "{err}"
    );
    for field in ["replay", "tail", "range", "auth", "parent", "position"] {
        let mut changed = manifest.clone();
        match field {
            "replay" => changed.replayCommitment = B256::ZERO,
            "tail" => changed.lastBlockId = B256::ZERO,
            "range" => changed.endHeight += 1,
            "auth" => changed.authListCommitment = B256::ZERO,
            "parent" => changed.parentBlockId = B256::ZERO,
            _ => {
                let mut reordered = hashes.clone();
                reordered.swap(0, 1);
                changed.blobHashesRoot = metis_da_blob::manifest::blob_hash_root(&reordered);
            }
        }
        assert_ne!(changed.id(), id);
        assert!(
            changed
                .bind_replay(
                    id,
                    settlement,
                    domain,
                    (&hashes, &blobs),
                    expanded_bytes,
                    |_| Ok(())
                )
                .is_err()
        );
        let result = changed.bind_replay(
            changed.id(),
            settlement,
            domain,
            (&hashes, &blobs),
            expanded_bytes,
            |_| Ok(()),
        );
        assert!(result.is_err());
    }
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
    use alloy_primitives::B256;
    use alloy_sol_types::SolValue;
    use metis_da_blob::{
        manifest::BatchManifest,
        settlement::{OpeningPosition, SettlementPublicValues, opening_digest, pack_opening},
    };
    use metis_protocol::{BlockIDDomain, Hash};
    let vector: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/current-range.json"
    ))?;
    let bytes = |key: &str| hex::decode(vector[key].as_str().unwrap().trim_start_matches("0x"));
    let hash = |key: &str| vector[key].as_str().unwrap().parse::<B256>();
    let (manifest,) = <(BatchManifest,)>::abi_decode_params_validate(&bytes("manifest")?)?;
    let raw = bytes("publicValues")?;
    let values = SettlementPublicValues::abi_decode_validate(&raw)?;
    assert_eq!(values.abi_encode(), raw);
    assert_eq!(values.batch, manifest.id());
    assert_eq!(values.replay, manifest.replayCommitment);
    let mut blob = [0u8; BLOB_BYTES];
    for (src, word) in bytes("stream")?
        .chunks(31)
        .zip(blob.as_chunks_mut::<32>().0)
    {
        word[1..1 + src.len()].copy_from_slice(src);
    }
    let hashes: Vec<B256> = serde_json::from_value(vector["blobVersionedHashes"].clone())?;
    let results = manifest.bind_replay(
        values.batch,
        values.instance,
        BlockIDDomain(Hash(hash("blockDomain")?.0)),
        (&hashes, &[blob]),
        16 << 20,
        |_| Ok(()),
    )?;
    let (z, y) = results[0];
    let opening = &vector["opening"];
    let commitment = hex::decode(
        opening["Commitment"]
            .as_str()
            .unwrap()
            .trim_start_matches("0x"),
    )?;
    let proof = hex::decode(opening["Proof"].as_str().unwrap().trim_start_matches("0x"))?;
    let packed = pack_opening(
        z,
        y,
        commitment.as_slice().try_into()?,
        proof.as_slice().try_into()?,
    );
    assert_eq!(packed.as_slice(), bytes("packedOpenings")?);
    assert_eq!(
        [&hashes[0][..], &z[..], &y[..], &commitment, &proof].concat(),
        bytes("pointEvaluationInput")?,
    );
    let digest = opening_digest(&[OpeningPosition {
        index: 0,
        versionedHash: hashes[0],
        z,
        y,
    }]);
    assert_eq!(digest, hash("openingDigest")?);
    assert_eq!(digest, values.openings);
    assert_eq!(values.accepted_id(), hash("acceptedID")?);
    Ok(())
}

#[test]
fn backlog_ranges_bind_five_signed_records() -> anyhow::Result<()> {
    use alloy_primitives::B256;
    use alloy_sol_types::SolValue;
    use metis_da_blob::manifest::{BatchManifest, ReplayAccumulator};
    use metis_protocol::{BlockIDDomain, Hash};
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
    let profile: Value = serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
    let domain = BlockIDDomain(Hash(
        profile["BlockIDDomain"]
            .as_str()
            .unwrap()
            .parse::<B256>()?
            .0,
    ));
    let mut parent: B256 = history["Genesis"]["GenesisBlockID"]
        .as_str()
        .unwrap()
        .parse()?;
    let ranges = fixture["Ranges"].as_array().unwrap();
    assert_eq!(ranges.len(), 3);
    assert_eq!(fixture["Profiles"].as_array().unwrap().len(), 1);
    assert_eq!(
        fixture["Profiles"][0]["profile"],
        profile["ProtocolProfileID"]
    );
    for (range, (first, last)) in ranges.iter().zip([(1, 1), (2, 2), (3, 5)]) {
        use metis_protocol::normal::ReplayRecord;
        let expected_profile: B256 =
            serde_json::from_value(fixture["Profiles"][0]["profile"].clone())?;
        let manifest =
            BatchManifest::abi_decode_validate(&hex::decode(range["Manifest"].as_str().unwrap())?)?;
        assert_eq!(
            (
                manifest.startHeight,
                manifest.endHeight,
                manifest.parentBlockId
            ),
            (first, last, parent)
        );
        let mut replay = ReplayAccumulator::new(&manifest, domain)?;
        for h in first..=last {
            let record = hex::decode(
                history["Steps"][(h - 1) as usize]["Record"]
                    .as_str()
                    .unwrap(),
            )?;
            let signed = ReplayRecord::decode_canonical(&record)?;
            assert_eq!(signed.open.protocol_profile, expected_profile.0);
            if h == 4 {
                use tree_hash::TreeHash;
                let mut changed = signed.replay_inputs();
                changed.open.protocol_profile[0] ^= 1;
                changed.body.open_root = changed.open.tree_hash_root().0;
                changed.header.body_root = changed.body.root();
                assert_eq!(
                    replay.push_replay(&changed).unwrap_err().to_string(),
                    "record context differs from batch profile or header"
                );
            }
            replay.push(&record)?;
        }
        assert_eq!(replay.finish()?, manifest.replayCommitment);
        parent = manifest.lastBlockId;
    }
    Ok(())
}

#[test]
fn proven_replay_stream_rejects_authentication_suffix_and_over_budget() -> anyhow::Result<()> {
    use alloy_primitives::{B256, keccak256};
    use alloy_sol_types::SolValue;
    use metis_da_blob::manifest::{BatchManifest, ReplayAccumulator, visit_proven_stream};
    use metis_protocol::{BlockIDDomain, Hash};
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
    let manifest =
        BatchManifest::abi_decode_validate(&hex::decode(fixture["manifest"].as_str().unwrap())?)?;
    let block_domain: B256 = serde_json::from_value(fixture["blockDomain"].clone())?;
    let domain = BlockIDDomain(Hash(block_domain.0));
    let mut replay = ReplayAccumulator::new(&manifest, domain)?;
    let mut heights = Vec::new();
    visit_proven_stream(stream, expanded, |record| {
        replay.push_replay(&record)?;
        heights.push(record.header.height);
        Ok(())
    })?;
    assert_eq!(replay.finish()?, manifest.replayCommitment);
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
