#[cfg(feature = "kzg")]
#[path = "segment/anchor.rs"]
mod anchor;
#[path = "../../test-support/published.rs"]
mod published;
use published::opening;
mod common;

use alloy_primitives::{B256, hex};
use metis_da_blob::BLOB_BYTES;
use metis_da_blob::manifest::{BatchBudgetError, BatchManifest};
use metis_protocol::normal::ReplayInputs;
use metis_protocol::proof_artifact::AvailabilityStatement;

/// Replay a Batch from its Blobs. With `kzg` this is `bind_replay`, which
/// recomputes the commitment of every Blob. Without it the Blobs are already
/// authenticated test inputs, supplied as a caller that verified them does,
/// and the stream they unpack to is replayed with `bind_stream_with`. The
/// fixture performs no Blob authentication itself.
fn bind_replay(
    manifest: &BatchManifest,
    id: B256,
    carriers: (&[B256], &[[u8; BLOB_BYTES]]),
    opening: &metis_da_blob::manifest::PublishedOpening,
    max_raw_bytes: usize,
    visit: impl FnMut(ReplayInputs) -> anyhow::Result<()>,
) -> anyhow::Result<AvailabilityStatement> {
    #[cfg(feature = "kzg")]
    return manifest.bind_replay(id, carriers, opening, max_raw_bytes, visit);

    #[cfg(not(feature = "kzg"))]
    {
        use metis_da_blob::{CAPACITY, unpack_payload};

        let (hashes, blobs) = carriers;
        anyhow::ensure!(
            blobs.len() == hashes.len() && hashes.len() == manifest.blob_count()?,
            "invalid carrier length"
        );
        let length = usize::try_from(manifest.encoded_length)?;
        let mut stream = Vec::with_capacity(length);

        for blob in blobs {
            let used = (length - stream.len()).min(CAPACITY);
            stream.extend(unpack_payload(blob, used)?);
        }

        let schedule = metis_protocol::ReplaySchedule::client(manifest.network_instance_id);
        let replayed =
            manifest.bind_stream_with(schedule, &stream, opening, max_raw_bytes, visit)?;
        manifest.available(id, hashes, replayed)
    }
}

#[path = "common/compact.rs"]
mod compact;
use compact::{project, uncompressed_stream};

#[cfg(feature = "kzg")]
fn first_opening(
    history: &serde_json::Value,
) -> anyhow::Result<&'static metis_da_blob::manifest::PublishedOpening> {
    let bytes = hex::decode(history["Steps"][0]["Record"].as_str().unwrap())?;
    let r = metis_protocol::normal::ReplayRecord::decode_canonical(&bytes)?;
    Ok(opening(r.body.context.parent.consensus_root.into()))
}

fn genesis_opening() -> &'static metis_da_blob::manifest::PublishedOpening {
    let raw = include_bytes!("../../../spec/testvectors/normal.ssz");
    let r = metis_protocol::normal::ReplayRecord::decode_canonical(raw).unwrap();
    opening(r.body.context.parent.consensus_root.into())
}

fn genesis_published() -> alloy_primitives::B256 {
    genesis_opening().parent_published_anchor_root
}

#[test]
fn invalid_transaction_public_input() -> anyhow::Result<()> {
    use metis_da_blob::manifest::visit_proven_stream;
    use metis_protocol::normal::{INVALID_TRANSACTION, ReplayRecord};
    use ssz::Encode;
    // Two consecutive penalties exercise both prefix forms. The third
    // record settles them with the same inherited publication.
    let history: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/requests/TestInvalidTransactionSettlement.json"
    ))?;
    let steps = history["Steps"].as_array().unwrap();
    let mut rows = Vec::new();
    let mut records = Vec::new();
    let mut prior = None;
    for step in steps {
        let r = ReplayRecord::decode_canonical(&hex::decode(step["Record"].as_str().unwrap())?)?;
        let raw = r.replay_inputs().as_ssz_bytes();
        let compact = project(&raw, prior);
        if records.len() < 2 {
            let prefix = if prior.is_none() { 426 } else { 242 };
            assert_eq!(compact[prefix - 1], INVALID_TRANSACTION);
            assert_eq!(&compact[prefix..], &r.original_input[..]);
        }
        prior = Some(r.header.kind);
        rows.push(compact);
        records.push(raw);
    }
    let stream = uncompressed_stream(&rows);
    let mut i = 0;
    visit_proven_stream(&stream, genesis_published(), usize::MAX, |r, anchor| {
        assert!(anchor.is_none());
        assert_eq!(r.as_ssz_bytes(), records[i]);
        let roots: Vec<B256> = serde_json::from_value(steps[i]["AuthStatementRoots"].clone())?;
        assert_eq!(
            r.auth_roots()?,
            roots.into_iter().map(|root| root.0).collect::<Vec<_>>()
        );
        i += 1;
        Ok(())
    })?;
    assert_eq!(i, 4);
    rows[1][241] = 7;
    assert!(
        visit_proven_stream(
            &uncompressed_stream(&rows),
            genesis_published(),
            usize::MAX,
            |_, _| {
                panic!("unknown predicate reached delivery");
            }
        )
        .is_err()
    );
    Ok(())
}

#[test]
fn compact_projection_and_limits() -> anyhow::Result<()> {
    use metis_da_blob::manifest::visit_proven_stream;
    use ssz::Encode;
    let v: serde_json::Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/da/compact.json"))?;
    let bytes = |x: &serde_json::Value| hex::decode(x.as_str().unwrap()).unwrap();
    let synthetic = B256::repeat_byte(0x4d);
    let none = uncompressed_stream;
    let matrix = v["matrix"].as_array().unwrap();
    let mut rows = vec![];
    let mut first = vec![];
    let mut prior = None;
    for row in matrix {
        let s = bytes(&row["ssz"]);
        let tail = &s[u32::from_le_bytes(s[189..193].try_into()?) as usize..];
        for (name, p) in [("first", None), ("next", prior)] {
            let mut raw = bytes(&row[name]);
            raw.extend(tail);
            assert_eq!(project(&s, p), raw);
            if name == "next" {
                rows.push(raw)
            } else {
                first.push(raw)
            }
        }
        prior = Some(s[32]);
    }
    let mut i = 0;
    visit_proven_stream(&none(&rows), synthetic, usize::MAX, |r, _| {
        assert_eq!(r.as_ssz_bytes(), bytes(&matrix[i]["ssz"]));
        assert_eq!(
            project(&r.as_ssz_bytes(), i.checked_sub(1).map(|j| rows[j][0] & 3)),
            rows[i]
        );
        i += 1;
        Ok(())
    })?;
    assert_eq!(i, 24);
    let repeated = &v["repeatedKey"];
    let mut roots = vec![];
    let stream = bytes(&repeated["stream"]);
    let keys = visit_proven_stream(&stream, synthetic, usize::MAX, |r, _| {
        assert_eq!(r.as_ssz_bytes(), bytes(&repeated["ssz"][roots.len()]));
        let auth = r.auth_roots()?;
        assert_eq!(auth.len(), 3);
        roots.push(auth[2]);
        Ok(())
    })?;
    assert_eq!((keys.len(), roots.len()), (1, 2));
    assert_eq!(
        keys.keys().next().unwrap().as_slice(),
        bytes(&repeated["id"])
    );
    assert_ne!(roots[0], roots[1]);
    // A single raw Segment can exceed the signature download page size.
    // Each Validator is NORMAL, so each successor opens its parent EL root.
    let mut long = vec![first[7].clone()];
    let first_time = u64::from_le_bytes(long[0][345..353].try_into()?);
    for i in 1..=1024u64 {
        let mut next = rows[11].clone();
        let t = first_time + i;
        for offset in [65, 73, 193] {
            next[offset..offset + 8].copy_from_slice(&t.to_le_bytes());
        }
        long.push(next);
    }
    let mut through = 7;
    visit_proven_stream(&none(&long), synthetic, usize::MAX, |r, _| {
        through += 1;
        assert_eq!(r.header.height, through);
        Ok(())
    })?;
    assert_eq!(through, 1032);
    let mut count = 0;
    visit_proven_stream(
        &bytes(&v["frames"]["valid"]),
        genesis_published(),
        1648,
        |r, _| {
            assert_eq!(r.as_ssz_bytes(), bytes(&v["ssz"][count]));
            count += 1;
            Ok(())
        },
    )?;
    assert_eq!(count, 2);
    let invalid = v["frames"]["invalid"].as_object().unwrap();
    assert_eq!(invalid.len(), 13);
    for (name, stream) in invalid {
        let err = visit_proven_stream(&bytes(stream), genesis_published(), usize::MAX, |_, _| {
            panic!("early visit {name}")
        })
        .expect_err(name);
        if name == "concatenated" {
            assert_eq!(err.to_string(), "trailing or incomplete Zstd frame");
        }
    }
    for (j, row) in first.iter().enumerate() {
        visit_proven_stream(
            &none(std::slice::from_ref(row)),
            synthetic,
            usize::MAX,
            |r, _| {
                assert_eq!(r.as_ssz_bytes(), bytes(&matrix[j]["ssz"]));
                Ok(())
            },
        )?;
        for cut in 0..bytes(&matrix[j]["first"]).len() {
            assert!(
                visit_proven_stream(
                    &none(&[row[..cut].to_vec()]),
                    synthetic,
                    usize::MAX,
                    |_, _| panic!("truncated prefix")
                )
                .is_err()
            );
        }
    }
    let tails = &v["candidateTails"];
    let a = &first[tails["first"].as_u64().unwrap() as usize];
    let b = bytes(&matrix[tails["second"].as_u64().unwrap() as usize]["next"]);
    assert_eq!(u64::from_le_bytes(b[81..89].try_into()?), 1 << 20);
    let cases = tails["cases"].as_array().unwrap();
    assert_eq!(cases.len(), 4);
    for case in cases {
        let mut row = b.clone();
        let limit = case["limit"].as_u64().unwrap();
        row[81..89].copy_from_slice(&limit.to_le_bytes());
        let len = case["length"].as_u64().unwrap() as usize;
        row.resize(row.len() + len, tails["fill"].as_u64().unwrap() as u8);
        let stream = none(&[a.clone(), row]);
        let mut calls = 0;
        let result = visit_proven_stream(&stream, synthetic, usize::MAX, |_, _| {
            calls += 1;
            Ok(())
        });
        assert_eq!(case["callbacks"], calls, "limit {limit}, tail {len}");
        if calls == 2 {
            result?;
        } else {
            let expected = if len as u64 > limit {
                "oversized compact tail"
            } else {
                "invalid compact context"
            };
            assert_eq!(result.unwrap_err().to_string(), expected);
        }
    }
    let mut locator_visits = vec![];
    for case in v["invalid"].as_array().unwrap() {
        let j = case["index"].as_u64().unwrap() as usize;
        let mut row = first[j].clone();
        let offset = case["offset"].as_u64().unwrap() as usize;
        let change = bytes(&case["bytes"]);
        row[offset..offset + change.len()].copy_from_slice(&change);
        if matches!(case["reason"].as_str(), Some("index" | "stage")) {
            // A bad fixed-width locator in the second record must prevent
            // delivery of the preceding valid Validator NORMAL as well.
            assert_eq!(first[j - 1][0], 5);
            let mut next = rows[j].clone();
            let pos = offset - (row.len() - next.len());
            next[pos..pos + change.len()].copy_from_slice(&change);
            let stream = none(&[first[j - 1].clone(), next]);
            let mut calls = 0;
            let err = visit_proven_stream(&stream, synthetic, usize::MAX, |_, _| {
                calls += 1;
                Ok(())
            })
            .unwrap_err();
            assert_eq!(err.to_string(), "invalid key reveal fault locator");
            locator_visits.push(calls);
        }
        let expected = match case["reason"].as_str().unwrap() {
            "tag" => "unknown compact tag",
            "height" => "zero compact height",
            "open" | "execution" => "invalid execution time or protocol version",
            "attempt" => "invalid frozen Open context",
            "early-selection" | "late-selection" => "invalid selection window",
            "early-result" | "no-reveal" => "premature auction result",
            "candidate-limit" => "invalid compact context",
            "recovery" => "invalid recovery window",
            "overflow" => "decision deadline overflow",
            "length" => "invalid candidate descriptor",
            "predicate" => "invalid predicate",
            "index" | "stage" => "invalid key reveal fault locator",
            _ => panic!("unknown negative vector: {case}"),
        };
        let err = visit_proven_stream(&none(&[row]), synthetic, usize::MAX, |_, _| {
            panic!("{case}")
        })
        .unwrap_err();
        assert_eq!(err.to_string(), expected, "{case}");
    }
    assert_eq!(locator_visits, [0; 3]);
    let err = visit_proven_stream(&bytes(&v["same"]), genesis_published(), 7, |_, _| {
        panic!("framing exceeded")
    })
    .unwrap_err();
    assert_eq!(
        err.downcast_ref::<BatchBudgetError>(),
        Some(&BatchBudgetError::Framing)
    );
    for case in v["failures"].as_array().unwrap() {
        let name = case[0].as_str().unwrap();
        let mut stream = bytes(&v[name]);
        let limit = case[1].as_u64().unwrap() as usize;
        let mut calls = 0;
        let err = visit_proven_stream(&stream, genesis_published(), limit, |_, _| {
            calls += 1;
            Ok(())
        })
        .unwrap_err();
        let expected = match case[3].as_str().unwrap() {
            "Q" => BatchBudgetError::Compact,
            "R" => BatchBudgetError::Expanded,
            _ => panic!("{case}"),
        };
        assert_eq!(
            err.downcast_ref::<BatchBudgetError>(),
            Some(&expected),
            "{case}"
        );
        assert_eq!(case[2], calls);

        // Keep q unchanged but fail during decoding, after Q and before R.
        let (probe, decode_error) = match name {
            "same" => (bytes(&v["frames"]["invalid"]["checksum"]), "frame checksum"),
            "split" => {
                // Zero the second record length after the first 437-byte body.
                let offset = 4 + 22 + 437 + 22;
                stream[offset..offset + 4].fill(0);
                (stream, "invalid record extent")
            }
            _ => panic!("{case}"),
        };
        let expected_error = if expected == BatchBudgetError::Compact {
            "batch compact byte budget exceeded (Q)"
        } else {
            decode_error
        };
        let err =
            visit_proven_stream(&probe, genesis_published(), limit, |_, _| Ok(())).unwrap_err();
        assert_eq!(err.to_string(), expected_error, "{case}");
    }
    // Isolate the expanded Segment budget with individually admissible tails.
    for n in [0, 1] {
        let mut a = bytes(&matrix[8]["first"]);
        let mut b = bytes(&matrix[9]["next"]);
        a[265..273].copy_from_slice(&(8u64 << 20).to_le_bytes());
        b[81..89].copy_from_slice(&(8u64 << 20).to_le_bytes());
        for row in [&mut a, &mut b] {
            row.resize(row.len() + (8 << 20) - 816, 0);
        }
        b.resize(b.len() + n, 0);
        let mut calls = 0;
        let stream = none(&[a, b]);
        let result = visit_proven_stream(&stream, synthetic, usize::MAX, |_, _| {
            calls += 1;
            Ok(())
        });
        if n == 0 {
            result?;
            assert_eq!(calls, 2);
        } else {
            assert_eq!(
                result.unwrap_err().to_string(),
                "segment expanded byte budget exceeded"
            );
            assert_eq!(calls, 0);
        }
    }
    // Two consecutive malformed deliveries. The declarations allow the
    // full 8 MiB candidate limit; both records must leave preflight together.
    let mut a = bytes(&matrix[8]["first"]);
    let mut b = bytes(&matrix[9]["next"]);
    a[265..273].copy_from_slice(&(8u64 << 20).to_le_bytes());
    b[81..89].copy_from_slice(&(8u64 << 20).to_le_bytes());
    a.resize(a.len() + (8 << 20), 0);
    b.resize(b.len() + (8 << 20) - 2 * 816, 0);
    let mut lengths = Vec::new();
    visit_proven_stream(&none(&[a.clone(), b]), synthetic, usize::MAX, |r, _| {
        lengths.push(r.ssz_bytes_len() + 4);
        Ok(())
    })?;
    assert_eq!(lengths, [(8 << 20) + 816, (8 << 20) - 816]);
    a.push(0);
    assert_eq!(
        visit_proven_stream(&none(&[a]), synthetic, usize::MAX, |_, _| panic!(
            "oversized candidate"
        ))
        .unwrap_err()
        .to_string(),
        "oversized compact tail"
    );
    Ok(())
}

#[test]
fn compact_batch_budget_with_dictionary() -> anyhow::Result<()> {
    use metis_da_blob::manifest::visit_proven_stream;
    // Keep the first eight heights and charge a populated dictionary. The
    // last frame is deliberately too short to contain a Zstd descriptor.
    let exact = include_bytes!("../../../spec/testvectors/da/segment/expanded-limit.bin");
    let first_len = usize::try_from(u64::from_le_bytes(exact[18..26].try_into()?))?;
    let first = &exact[4..4 + 22 + first_len];
    let v: serde_json::Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/da/compact.json"))?;
    let repeated = hex::decode(v["repeatedKey"]["stream"].as_str().unwrap())?;
    let dict = &repeated[4 + u32::from_le_bytes(repeated[..4].try_into()?) as usize..];
    assert_eq!(dict.len(), 1994);
    assert_eq!(u64::from_le_bytes(first[6..14].try_into()?), 16_641_760);
    for (q, expected) in [
        (33_292_288u64, "truncated Zstd frame descriptor"),
        (33_292_289, "batch compact byte budget exceeded (Q)"),
    ] {
        let mut stream = u32::try_from(first.len() + 22 + 1)?.to_le_bytes().to_vec();
        stream.extend(first);
        stream.extend(1u16.to_le_bytes());
        stream.extend(1u32.to_le_bytes());
        stream.extend((q - 4 - 1994 - 16_641_760).to_le_bytes());
        stream.extend(1u64.to_le_bytes());
        stream.push(0);
        stream.extend(dict);
        let mut calls = 0;
        let err = visit_proven_stream(&stream, B256::ZERO, usize::MAX, |_, _| {
            calls += 1;
            Ok(())
        })
        .unwrap_err();
        assert_eq!(calls, 8);
        assert_eq!(err.to_string(), expected, "Q={q}");
    }
    Ok(())
}

#[cfg(feature = "kzg")]
#[test]
fn compact_batch_statement_budget() -> anyhow::Result<()> {
    use metis_da_blob::manifest::{BatchManifest, blob_hash_root};
    use ssz::Encode;

    let v: serde_json::Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/da/compact.json"))?;
    let current: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/current-range.json"
    ))?;
    let base = BatchManifest::decode(&hex::decode(current["manifest"].as_str().unwrap())?)?;
    for (layout, provisional) in [("same", 0), ("split", 1)] {
        let stream = hex::decode(v[layout].as_str().unwrap())?;
        let blob = common::pack_blob(&stream);
        let hashes = [metis_da_blob::blob_versioned_hash(&blob)?];
        // Rebind only the physical carrier. Both canonical folds are fixed.
        let mut m = base.clone();
        m.encoded_length = stream.len() as u64;
        m.blob_hashes_root = blob_hash_root(&hashes);
        for limit in [1647, 1648] {
            let mut calls = 0;
            let result = m.bind_replay(
                m.id(),
                (&hashes, std::slice::from_ref(&blob)),
                genesis_opening(),
                limit,
                |row| {
                    assert_eq!(
                        row.as_ssz_bytes(),
                        hex::decode(v["ssz"][calls].as_str().unwrap())?
                    );
                    calls += 1;
                    Ok(())
                },
            );
            if limit == 1647 {
                assert_eq!(
                    result.unwrap_err().downcast_ref::<BatchBudgetError>(),
                    Some(&BatchBudgetError::Expanded)
                );
                assert_eq!(calls, provisional, "{layout}");
            } else {
                assert_eq!(result?, m.statement());
                assert_eq!(calls, 2);
            }
        }
    }
    Ok(())
}

#[cfg(feature = "kzg")]
#[test]
fn scheduled_compact_replay() -> anyhow::Result<()> {
    use alloy_primitives::B256;
    use metis_da_blob::manifest::BatchManifest;
    use metis_protocol::{ProtocolVersion, ReplaySchedule, Schedule};
    use serde_json::Value;
    use ssz::Encode;
    let dir = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors");
    let history: Value = serde_json::from_reader(flate2::read::GzDecoder::new(
        std::fs::File::open(dir.join("execution-parameters/scheduled-backlog.json.gz"))?,
    ))?;
    let physical: Vec<Value> =
        serde_json::from_slice(&std::fs::read(dir.join("da/scheduled.json"))?)?;
    let expected: Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/da/compact.json"))?;
    let upgrades: Vec<metis_protocol::ProtocolUpgrade> =
        serde_json::from_value(history["Upgrades"].clone())?;
    assert_eq!(physical.len(), 3);
    let mut count = 0;
    for (i, v) in physical.iter().enumerate() {
        let m = BatchManifest::decode(&hex::decode(v["Manifest"].as_str().unwrap())?)?;
        let mut base: BatchManifest = serde_json::from_value(history["Batches"][i].clone())?;
        base.blob_hashes_root = m.blob_hashes_root;
        base.encoded_length = m.encoded_length;
        assert_eq!(m.abi_encode(), base.abi_encode());
        let id: B256 = serde_json::from_value(v["BatchID"].clone())?;
        let hashes: Vec<B256> = serde_json::from_value(v["Hashes"].clone())?;
        assert_eq!(m.id(), id);
        assert_eq!(v["Stream"], expected["scheduled"][i]["stream"]);
        let stream = hex::decode(v["Stream"].as_str().unwrap())?;
        let blob = common::pack_blob(&stream);
        let carriers = (hashes.as_slice(), std::slice::from_ref(&blob));
        let version = ProtocolVersion(i as u32 + 1);
        let prefix = serde_json::from_value(history["Prefixes"][i].clone())?;
        assert_eq!(v["Prefix"], history["Prefixes"][i]);
        let plan = Schedule::new(ProtocolVersion::V1, 0, upgrades[..i].to_vec())?;
        let witness =
            |p, config| ReplaySchedule::from_witness(base.network_instance_id, version, p, config);
        assert!(witness(B256::ZERO, &plan).is_err());
        let extended = Schedule::new(ProtocolVersion::V1, 0, upgrades.clone())?;
        if i < 2 {
            assert!(witness(prefix, &extended).is_err());
        }
        let schedule = witness(prefix, &plan)?;
        let first = hex::decode(history["Rows"][count]["Replay"].as_str().unwrap())?;
        let proof = opening(B256::from_slice(&first[317..349]));
        let checked = m.bind_replay_with(schedule, id, carriers, proof, usize::MAX, |record| {
            assert_eq!(record.header.height as usize, count + 1);
            assert_eq!(record.body.context.protocol_version, version);
            assert_eq!(
                record.as_ssz_bytes(),
                hex::decode(history["Rows"][count]["Replay"].as_str().unwrap())?
            );
            count += 1;
            Ok(())
        });
        #[cfg(not(metis_test_versions))]
        if i == 1 {
            assert_eq!(count, 1);
            assert_eq!(
                checked.unwrap_err().to_string(),
                format!(
                    "unsupported protocol version 2 active at {}",
                    upgrades[0].timestamp
                )
            );
            return Ok(());
        }
        assert_eq!(checked?, m.statement());
        if i > 0 {
            assert!(
                m.bind_replay(id, carriers, proof, usize::MAX, |_| Ok(()))
                    .is_err()
            );
        }
    }
    assert_eq!(count, 5);
    Ok(())
}

#[cfg(feature = "kzg")]
#[test]
fn state_shard_carrier() -> anyhow::Result<()> {
    use metis_da_blob::{
        CAPACITY,
        manifest::{BatchManifest, blob_hash_root},
    };
    let dir = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors");
    let history: serde_json::Value = serde_json::from_reader(std::fs::File::open(
        dir.join("requests/TestMaximumRecoveryRecords.json"),
    )?)?;
    let proof = first_opening(&history)?;
    let mut stream = vec![0; 4];
    let mut starts = vec![];
    for step in history["Steps"].as_array().unwrap() {
        starts.push(stream.len());
        let wire = hex::decode(step["Record"].as_str().unwrap())?;
        let row = project(
            &wire[16..u32::from_le_bytes(wire[4..8].try_into()?) as usize],
            None,
        );
        stream.extend(0u16.to_le_bytes());
        stream.extend(1u32.to_le_bytes());
        stream.extend(((row.len() + 4) as u64).to_le_bytes().repeat(2));
        stream.extend((row.len() as u32).to_le_bytes());
        stream.extend(row);
    }
    let extent = u32::try_from(stream.len() - 4)?;
    stream[..4].copy_from_slice(&extent.to_le_bytes());
    stream.extend(0u32.to_le_bytes());
    let blobs = stream
        .chunks(CAPACITY)
        .map(common::pack_blob)
        .collect::<Vec<_>>();
    assert_eq!(blobs.len(), 16);
    let hashes = blobs
        .iter()
        .map(metis_da_blob::blob_versioned_hash)
        .collect::<anyhow::Result<Vec<_>>>()?;
    let vector: serde_json::Value =
        serde_json::from_reader(std::fs::File::open(dir.join("da/state-shards.json"))?)?;
    let manifest = BatchManifest::decode(&hex::decode(vector["manifest"].as_str().unwrap())?)?;
    assert_eq!(blob_hash_root(&hashes), manifest.blob_hashes_root);
    manifest.bind_replay(manifest.id(), (&hashes, &blobs), proof, usize::MAX, |_| {
        Ok(())
    })?;
    // Drop H2 or swap H2/H3. All openings are legal Segment starts.
    for omit in [true, false] {
        let mut edited = stream[..starts[1]].to_vec();
        edited.extend(&stream[starts[2]..starts[3]]);
        if !omit {
            edited.extend(&stream[starts[1]..starts[2]]);
        }
        edited.extend(&stream[starts[3]..]);
        let extent = u32::try_from(edited.len() - 8)?;
        edited[..4].copy_from_slice(&extent.to_le_bytes());
        let blobs = edited
            .chunks(CAPACITY)
            .map(common::pack_blob)
            .collect::<Vec<_>>();
        let hashes = blobs
            .iter()
            .map(metis_da_blob::blob_versioned_hash)
            .collect::<anyhow::Result<Vec<_>>>()?;
        let mut m = manifest.clone();
        m.blob_hashes_root = blob_hash_root(&hashes);
        m.encoded_length = edited.len() as u64;
        assert_ne!(m.id(), manifest.id());
        let mut calls = 0;
        let error = m
            .bind_replay(m.id(), (&hashes, &blobs), proof, usize::MAX, |_| {
                calls += 1;
                Ok(())
            })
            .unwrap_err();
        assert_eq!(
            (calls, error.to_string().as_str()),
            (1, "discontinuous segment parent")
        );
    }
    Ok(())
}

#[cfg(feature = "kzg")]
#[test]
fn published_segment_and_pair_match_go_blobs() -> anyhow::Result<()> {
    let proof = genesis_opening();
    use metis_da_blob::{SEGMENT_CONTEXT_BYTES, pair, segment_public_values};

    let blob = include_bytes!("../../../spec/testvectors/da/segment/blob.bin");
    let expected = include_bytes!("../../../spec/testvectors/da/segment/public.bin");
    let v: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/segment/manifest.json"
    ))?;
    let m: metis_da_blob::manifest::BatchManifest = serde_json::from_value(v["Manifest"].clone())?;
    let mut range = m.clone();
    range.end_height = 62_345;
    metis_da_blob::manifest::ReplayAccumulator::new(&range)?;
    range.end_height += 1;
    assert_eq!(
        metis_da_blob::manifest::ReplayAccumulator::new(&range)
            .err()
            .unwrap()
            .to_string(),
        "invalid batch range or codec"
    );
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
        segment_public_values(
            schedule,
            &expected[..SEGMENT_CONTEXT_BYTES],
            &m,
            proof,
            blob
        )?,
        expected
    );

    let mut suffixed = *blob;
    let mut context = expected[..SEGMENT_CONTEXT_BYTES].to_vec();
    context[0] ^= 1;
    assert!(segment_public_values(schedule, &context, &m, proof, blob).is_err());
    context[0] ^= 1;
    for i in [64, 96, 100] {
        context[i] ^= 1;
        assert!(segment_public_values(schedule, &context, &m, proof, blob).is_err());
        context[i] ^= 1;
    }
    let extent = u32::from_be_bytes(context[132..].try_into()?);
    let offset = usize::try_from(extent)?;
    let mut suffix = vec![0; offset + 1];
    suffix[offset] = 1;
    for (byte, mask) in suffixed.iter_mut().zip(common::pack_blob(&suffix)) {
        *byte |= mask;
    }
    context[132..].copy_from_slice(&(extent + 1).to_be_bytes());
    let hash = metis_da_blob::blob_versioned_hash(&suffixed)?;
    context[100..132].copy_from_slice(hash.as_slice());
    let mut republished = m.clone();
    republished.blob_hashes_root = metis_da_blob::manifest::blob_hash_root(&[hash]);
    republished.encoded_length += 1;
    context[64..96].copy_from_slice(republished.id().as_slice());
    assert!(segment_public_values(schedule, &context, &republished, proof, &suffixed).is_err());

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
            proof,
            chunks.try_into()?
        )?,
        expected
    );
    Ok(())
}

#[test]
fn standalone_replay_candidate_limits() -> anyhow::Result<()> {
    use metis_da_blob::manifest::{BatchManifest, ReplayAccumulator};
    use metis_protocol::{
        ReplaySchedule,
        normal::{ReplayRecord, ScheduledOpen},
    };
    use serde_json::Value;

    let cases: Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/da/compact.json"))?;
    let segment: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/segment/manifest.json"
    ))?;
    let m: BatchManifest = serde_json::from_value(segment["Manifest"].clone())?;
    let signed =
        ReplayRecord::decode_canonical(include_bytes!("../../../spec/testvectors/normal.ssz"))?;
    let limits = cases["candidateLimits"].as_array().unwrap();
    assert_eq!(limits.len(), 4);
    for case in limits {
        let mut changed = signed.replay_inputs();
        changed.body.context.max_candidate_bytes = case["limit"].as_u64().unwrap();
        let mut replay = ReplayAccumulator::new(&m)?;
        if case["valid"].as_bool().unwrap() {
            let open = ScheduledOpen::new(
                ReplaySchedule::client(m.network_instance_id),
                m.start_execution_time,
            )?;
            replay.push_replay(changed.reconstruct(open)?.inputs())?;
        } else {
            changed.header.body_root = changed.body.root();
            assert_eq!(
                replay.push_replay(&changed).unwrap_err().to_string(),
                "candidate byte limit outside protocol bounds"
            );
        }
    }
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
    let actual = bind_replay(
        &m,
        hash("Batch"),
        (&hashes, std::slice::from_ref(blob)),
        genesis_opening(),
        expanded_bytes,
        |record| {
            assert_eq!(record.as_ssz_bytes(), unsigned);
            Ok(())
        },
    )?;
    assert_eq!(actual, m.statement());
    let error = bind_replay(
        &m,
        hash("Batch"),
        (&hashes, std::slice::from_ref(blob)),
        genesis_opening(),
        expanded_bytes - 1,
        |_| anyhow::bail!("visited record outside budget"),
    )
    .unwrap_err();
    assert_eq!(
        error.downcast_ref::<BatchBudgetError>(),
        Some(&BatchBudgetError::Expanded)
    );

    // A stream of another length is not the stream of the Manifest.
    let stream = metis_da_blob::unpack_payload(blob, usize::try_from(m.encoded_length)?)?;
    let schedule = metis_protocol::ReplaySchedule::client(m.network_instance_id);
    let replayed =
        m.bind_stream_with(schedule, &stream, genesis_opening(), expanded_bytes, |_| {
            Ok(())
        })?;
    assert_eq!(
        (replayed.batch(), replayed.replay_commitment()),
        (m.id(), m.replay_commitment)
    );

    // The replayed stream is the statement only under the expected BatchID
    // and the ordered hashes of the Manifest, and for the Manifest it was
    // replayed with.
    let id = hash("Batch");
    assert_eq!(m.available(id, &hashes, replayed)?, m.statement());
    assert!(m.available(B256::ZERO, &hashes, replayed).is_err());
    assert!(m.available(id, &[], replayed).is_err());
    assert!(m.available(id, &[hashes[0], hashes[0]], replayed).is_err());

    // A Manifest that differs in a field the replay does not fold has not
    // replayed this stream.
    let mut other = m.clone();
    other.encoded_length += 1;
    assert!(other.available(other.id(), &hashes, replayed).is_err());
    let short = &stream[..stream.len() - 1];
    assert!(
        m.bind_stream_with(schedule, short, genesis_opening(), expanded_bytes, |_| Ok(
            ()
        ))
        .is_err()
    );

    let mut tampered = signed;
    tampered.body.auction_mut().unwrap().selection.signed_time += 1;
    assert!(tampered.replay_inputs().verify_body_commitments().is_err());
    Ok(())
}

#[cfg(feature = "kzg")]
#[test]
fn maximum_signed_record_matches_geth_blobs() -> anyhow::Result<()> {
    use alloy_primitives::B256;
    use metis_da_blob::{CAPACITY, manifest::BatchManifest};
    use serde_json::Value;
    let dir = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors");
    let history: Value = serde_json::from_slice(&std::fs::read(
        dir.join("requests/TestMaximumEvidenceRecord.json"),
    )?)?;
    let vector: Value =
        serde_json::from_slice(&std::fs::read(dir.join("da/maximum-record-blobs.json"))?)?;
    let hash = |v: &Value| -> B256 { v.as_str().unwrap().parse().unwrap() };
    let manifest: BatchManifest = serde_json::from_value(vector["Manifest"].clone())?;
    let hashes: Vec<B256> = serde_json::from_value(vector["BlobVersionedHashes"].clone())?;
    let reframed_hashes: Vec<B256> =
        serde_json::from_value(vector["ReframedBlobVersionedHashes"].clone())?;
    let proof = first_opening(&history)?;
    let mut stream = Vec::new();
    let mut changed_terminal = Vec::new();
    let mut raw_bytes = 0;
    let mut merged_body = Vec::new();
    let mut prior = None;
    let mut keys = std::collections::BTreeMap::new();
    let mut unrelated_signer = None;
    use ssz::{Decode, Encode};
    for step in history["Steps"].as_array().unwrap() {
        let record = hex::decode(step["Record"].as_str().unwrap().strip_prefix("0x").unwrap())?;
        let signed = metis_protocol::normal::ReplayRecord::from_ssz_bytes(&record).unwrap();
        if unrelated_signer.is_none() {
            unrelated_signer = signed.signer_keys.first().map(|key| {
                (
                    key.id(signed.body.context.network_instance_id),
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
        let mut inputs = signed.replay;
        let ssz = inputs.as_ssz_bytes();
        raw_bytes += 4 + ssz.len();
        let record = project(&ssz, None);
        let next = project(&ssz, prior);
        prior = Some(inputs.header.kind);
        merged_body.extend((next.len() as u32).to_le_bytes());
        merged_body.extend(next);
        let length = (record.len() + 4) as u64;
        stream.extend_from_slice(&0u16.to_le_bytes());
        stream.extend_from_slice(&1u32.to_le_bytes());
        stream.extend_from_slice(&length.to_le_bytes());
        stream.extend_from_slice(&length.to_le_bytes());
        stream.extend_from_slice(&(record.len() as u32).to_le_bytes());
        if inputs.header.height == manifest.end_height {
            // Keep the payload and parent chain valid through the final record.
            inputs.header.consensus_root[0] ^= 1;
            changed_terminal.clone_from(&stream);
            changed_terminal.extend(project(&inputs.as_ssz_bytes(), None));
            inputs.header.consensus_root[0] ^= 1;
            let at = inputs.original_input.len() / 2;
            inputs.original_input[at] ^= 1;
            assert_eq!(
                inputs.auth_roots().unwrap_err().to_string(),
                "unattributable reveal bytes"
            );
        }
        stream.extend_from_slice(&record);
    }
    let pack = |stream: &[u8]| -> Vec<[u8; BLOB_BYTES]> {
        stream.chunks(CAPACITY).map(common::pack_blob).collect()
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
    assert_eq!(
        encode_proven_stream(&segments, &key_refs, genesis_published())?,
        stream
    );
    assert_eq!(
        visit_proven_stream(&stream, genesis_published(), expanded_bytes, |_, _| Ok(()))?,
        key_refs
    );
    if std::env::var_os("METIS_MEASURE_DICTIONARY").is_some() {
        let iterations = 100;
        let start = std::time::Instant::now();
        for _ in 0..iterations {
            let decoded = visit_proven_stream(
                std::hint::black_box(&stream),
                genesis_published(),
                expanded_bytes,
                |_, _| Ok(()),
            )?;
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
            metis_da_blob::manifest::visit_proven_stream(
                &replaced,
                genesis_published(),
                expanded_bytes,
                |_, _| Ok(())
            )
            .is_err()
        );
    }
    let mut duplicate = stream.clone();
    duplicate.copy_within(
        dictionary_start + 4..dictionary_start + 4 + entry_size,
        dictionary_start + 4 + entry_size,
    );
    assert!(
        metis_da_blob::manifest::visit_proven_stream(
            &duplicate,
            genesis_published(),
            expanded_bytes,
            |_, _| Ok(())
        )
        .is_err()
    );
    let mut missing = key_refs.clone();
    missing.pop_first();
    assert_eq!(
        encode_proven_stream(&segments, &missing, genesis_published())
            .unwrap_err()
            .to_string(),
        "missing public key dictionary entry"
    );
    let (id, algorithm, key) = unrelated_signer.unwrap();
    let mut extra = key_refs.clone();
    assert!(extra.insert(id, (algorithm, &key)).is_none());
    assert_eq!(
        encode_proven_stream(&segments, &extra, genesis_published())
            .unwrap_err()
            .to_string(),
        "unreferenced dictionary entry"
    );
    let mut reversed = stream.clone();
    reversed[dictionary_start + 4..dictionary_start + 4 + 2 * entry_size].rotate_left(entry_size);
    assert_eq!(
        visit_proven_stream(
            &reversed,
            genesis_published(),
            expanded_bytes,
            |_, _| Ok(())
        )
        .unwrap_err()
        .to_string(),
        "invalid dictionary entry"
    );
    let blobs = pack(&stream);
    let id = hash(&vector["Batch"]);
    let expected = manifest.statement();
    assert_eq!(
        manifest.bind_replay(id, (&hashes, &blobs), proof, expanded_bytes, |_| Ok(()))?,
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
        manifest.bind_replay_with(
            witness,
            id,
            (&hashes, &blobs),
            proof,
            expanded_bytes,
            |_| Ok(())
        )?,
        expected
    );
    assert!(
        manifest
            .bind_replay(id, (&hashes, &blobs), proof, expanded_bytes - 1, |_| Ok(()))
            .is_err()
    );
    let alternate: BatchManifest = serde_json::from_value(vector["ReframedManifest"].clone())?;
    let mut joined = Vec::new();
    joined.extend_from_slice(&0u16.to_le_bytes());
    joined.extend_from_slice(&4u32.to_le_bytes());
    joined.extend_from_slice(&(merged_body.len() as u64).to_le_bytes());
    joined.extend_from_slice(&(merged_body.len() as u64).to_le_bytes());
    joined.extend(merged_body);
    assert_eq!(
        frame(&joined).len(),
        alternate.encoded_length as usize,
        "reframed byte stream"
    );
    assert_eq!(alternate.id(), hash(&vector["ReframedBatch"]));
    assert_ne!(alternate.id(), id);
    assert_eq!(alternate.replay_commitment, manifest.replay_commitment);
    alternate.bind_replay(
        alternate.id(),
        (&reframed_hashes, &pack(&frame(&joined))),
        proof,
        expanded_bytes,
        |_| Ok(()),
    )?;
    let mut changed_bytes = stream.clone();
    changed_bytes[stream.len() / 2] ^= 1;
    let tampered = pack(&changed_bytes);
    let err = manifest
        .bind_replay(id, (&hashes, &tampered), proof, expanded_bytes, |_| {
            anyhow::bail!("visited record before Blob authentication")
        })
        .unwrap_err();
    assert!(err.to_string().contains("Blob KZG commitment"), "{err}");
    // Republish both mutations with valid Blob commitments and BatchIDs.
    // The descriptor of a delivered tail is reconstructed from its bytes.
    for (carriers, reason) in [
        (
            tampered,
            "batch replay commitment or terminal identity mismatch",
        ),
        (
            pack(&frame(&changed_terminal)),
            "batch replay commitment or terminal identity mismatch",
        ),
    ] {
        let new_hashes: Vec<_> = carriers
            .iter()
            .map(metis_da_blob::blob_versioned_hash)
            .collect::<anyhow::Result<_>>()?;
        let changed = BatchManifest {
            blob_hashes_root: metis_da_blob::manifest::blob_hash_root(&new_hashes),
            ..manifest.clone()
        };
        assert_ne!(changed.id(), id);
        let err = changed
            .bind_replay(
                changed.id(),
                (&new_hashes, &carriers),
                proof,
                expanded_bytes,
                |_| Ok(()),
            )
            .unwrap_err();
        assert_eq!(err.to_string(), reason);
    }
    let mut swapped = blobs.clone();
    swapped.swap(0, 1);
    assert!(
        manifest
            .bind_replay(id, (&hashes, &swapped), proof, expanded_bytes, |_| Ok(()))
            .is_err()
    );
    assert!(
        manifest
            .bind_replay(
                id,
                (&hashes, &blobs[1..]),
                proof,
                expanded_bytes,
                |_| Ok(())
            )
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
                .bind_replay(id, (&hashes, &blobs), proof, expanded_bytes, |_| Ok(()))
                .is_err()
        );
        let result = changed.bind_replay(
            changed.id(),
            (&hashes, &blobs),
            proof,
            expanded_bytes,
            |_| Ok(()),
        );
        assert!(result.is_err());
    }

    // The root of the swapped order is not the root the Manifest commits to:
    // the hashes are checked before any Blob is unpacked or record visited.
    let mut reordered = hashes.clone();
    reordered.swap(0, 1);
    let mut root = manifest.clone();
    root.blob_hashes_root = metis_da_blob::manifest::blob_hash_root(&reordered);
    let mut visits = 0;
    let error = root
        .bind_replay(root.id(), (&hashes, &blobs), proof, expanded_bytes, |_| {
            visits += 1;
            Ok(())
        })
        .unwrap_err();
    assert!(
        error
            .to_string()
            .contains("ordered Blob hashes differ from Manifest"),
        "{error}"
    );
    assert_eq!(visits, 0);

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
    visit_proven_stream(
        exact,
        alloy_primitives::B256::ZERO,
        usize::MAX,
        |record, _| {
            expanded += 4 + record.ssz_bytes_len();
            heights += 1;
            Ok(())
        },
    )?;
    assert_eq!((heights, expanded), (16, 33_292_288));
    let err = visit_proven_stream(
        overflow,
        alloy_primitives::B256::ZERO,
        usize::MAX,
        |_, _| Ok(()),
    )
    .unwrap_err();
    assert_eq!(
        err.downcast_ref::<BatchBudgetError>(),
        Some(&BatchBudgetError::Expanded)
    );
    assert_eq!(err.to_string(), "batch expanded byte budget exceeded (R)");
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
        cases: Vec<Case>,
    }
    #[derive(serde::Deserialize)]
    #[serde(rename_all = "camelCase")]
    struct Case {
        total: usize,
        group_index: usize,
        offset: usize,
        count: usize,
        leaf: B256,
        root: B256,
        proof: Vec<B256>,
    }
    let v: Vector = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/merkle-group.json"
    ))?;
    fn tree(leaves: &[B256], g: usize, proof: &mut Vec<B256>) -> B256 {
        if leaves.len() == 1 {
            return leaves[0];
        }
        let k = 1 << (leaves.len() - 1).ilog2();
        let a = tree(&leaves[..k], g, proof);
        let b = tree(&leaves[k..], g.checked_sub(k).unwrap_or(usize::MAX), proof);
        if g < leaves.len() {
            proof.push(if g < k { b } else { a });
        }
        keccak256((keccak256(b"METIS_BLOB_NODE_V1"), a, b).abi_encode_params())
    }
    assert_eq!(blob_hash_root(&[]), B256::ZERO);
    assert_eq!(blob_hash_root(&[B256::ZERO; 257]), B256::ZERO);
    for c in v.cases {
        let hashes = &v.hashes[..c.total];
        assert_eq!(c.offset, 6 * c.group_index);
        assert_eq!(c.count, 6.min(c.total - c.offset));
        let leaves: Vec<_> = hashes
            .chunks(6)
            .enumerate()
            .map(|(i, group)| {
                let mut bytes = (keccak256(b"METIS_BLOB_GROUP_V1"), i as u32).abi_encode_params();
                for h in group {
                    bytes.extend_from_slice(h.as_slice());
                }
                keccak256(bytes)
            })
            .collect();
        assert_eq!(leaves[c.group_index], c.leaf);
        let mut proof = Vec::new();
        let inner = tree(&leaves, c.group_index, &mut proof);
        assert_eq!(proof, c.proof);
        assert_eq!(
            keccak256(
                (keccak256(b"METIS_BLOB_ROOT_V1"), c.total as u32, inner).abi_encode_params()
            ),
            c.root
        );
        assert_eq!(blob_hash_root(hashes), c.root);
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
    let blob = common::pack_blob(&bytes("stream")?);
    let hashes: Vec<B256> = serde_json::from_value(vector["blobVersionedHashes"].clone())?;
    let result = bind_replay(
        &manifest,
        manifest.id(),
        (&hashes, &[blob]),
        opening(values.parent.consensusStateRoot),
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
    let history: Value = serde_json::from_slice(&std::fs::read(
        dir.join("requests/TestHubBacklogAcrossConsensusOnlyResults.json"),
    )?)?;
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
                signed.body.context.protocol_version,
                metis_protocol::ProtocolVersion::V1
            );
            if h == first {
                assert_eq!(
                    manifest.start_execution_time,
                    signed.body.context.execution_time
                );
            }
            if h == last {
                assert_eq!(
                    manifest.end_execution_time,
                    signed.body.context.execution_time
                );
            }
            if h == 4 {
                let mut changed = signed.replay_inputs();
                changed.body.context.protocol_version.0 = 2;
                assert_ne!(changed.body.root(), changed.header.body_root);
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
    assert_eq!(
        vector["compactExpandedBytes"],
        8 + u64::from_le_bytes(stream[10..18].try_into()?)
    );
    let digest: B256 = serde_json::from_value(vector["streamKeccak256"].clone())?;
    assert_eq!(keccak256(stream), digest);
    let manifest = BatchManifest::decode(&hex::decode(fixture["manifest"].as_str().unwrap())?)?;
    let mut replay = ReplayAccumulator::new(&manifest)?;
    let mut heights = Vec::new();
    visit_proven_stream(stream, genesis_published(), expanded, |record, _| {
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
        assert!(
            visit_proven_stream(invalid, genesis_published(), expanded, |_, _| Ok(())).is_err()
        );
    }
    let mut extended = stream.to_vec();
    extended.push(1);
    let size = u32::try_from(extended.len() - 4)?;
    extended[..4].copy_from_slice(&size.to_le_bytes());
    assert!(visit_proven_stream(&extended, genesis_published(), expanded, |_, _| Ok(())).is_err());
    let err = visit_proven_stream(stream, genesis_published(), expanded - 1, |_, _| {
        panic!("visited over-budget segment")
    })
    .unwrap_err();
    assert_eq!(
        err.downcast_ref::<BatchBudgetError>(),
        Some(&BatchBudgetError::Expanded)
    );
    Ok(())
}

// The ordered Blob hashes are checked before any record is visited, also for
// a single Blob whose Manifest commits to another hash root.
#[cfg(feature = "kzg")]
#[test]
fn mismatched_blob_root_visits_no_record() -> anyhow::Result<()> {
    use alloy_primitives::B256;
    use metis_da_blob::manifest::BatchManifest;

    let v: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/segment/manifest.json"
    ))?;
    let m: BatchManifest = serde_json::from_value(v["Manifest"].clone())?;
    let hashes: Vec<B256> = serde_json::from_value(v["BlobVersionedHashes"].clone())?;
    let blob = include_bytes!("../../../spec/testvectors/da/segment/blob.bin");
    let replay = |manifest: &BatchManifest| {
        let mut visits = 0;
        let result = manifest.bind_replay(
            manifest.id(),
            (&hashes, std::slice::from_ref(blob)),
            genesis_opening(),
            usize::MAX,
            |_| {
                visits += 1;
                Ok(())
            },
        );
        (visits, result)
    };

    let mut changed = m.clone();
    changed.blob_hashes_root.0[0] ^= 1;
    let (visits, result) = replay(&changed);
    assert!(
        result
            .unwrap_err()
            .to_string()
            .contains("ordered Blob hashes differ from Manifest")
    );
    assert_eq!(visits, 0);

    let (visits, result) = replay(&m);
    assert_eq!(result?, m.statement());
    assert_eq!(visits, 1);
    Ok(())
}
