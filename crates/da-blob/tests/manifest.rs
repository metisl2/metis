#[cfg(feature = "kzg")]
#[path = "../../test-support/published.rs"]
mod published;
use alloy_primitives::{B256, Bytes};
use anyhow::Result;
use metis_da_blob::manifest::{BatchManifest, ReplayAccumulator};
#[cfg(feature = "kzg")]
use published::opening;
use serde::Deserialize;

#[derive(Deserialize)]
struct Case {
    name: String,
    manifest: BatchManifest,
    abi: Bytes,
    #[serde(rename = "batchID")]
    batch_id: B256,
    #[serde(rename = "metadataCommitment")]
    metadata: B256,
}

#[derive(Deserialize)]
struct Mutation {
    reason: String,
    abi: Bytes,
}

#[derive(Deserialize)]
struct Vectors {
    cases: [Case; 3],
    malformed: Vec<Mutation>,
    reordered: Vec<Mutation>,
}

#[test]
fn packed_manifest_abi_and_batch_id() -> Result<()> {
    let vectors: Vectors = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/manifest-abi.json"
    ))?;
    for case in &vectors.cases {
        assert_eq!(case.abi.len(), 256);
        assert_eq!(case.manifest.abi_encode(), case.abi, "{}", case.name);
        let decoded = BatchManifest::decode(&case.abi)?;
        assert_eq!(decoded, case.manifest, "{}", case.name);
        assert_eq!(decoded.metadata_commitment(), case.metadata);
        assert_eq!(decoded.id(), case.batch_id, "{}", case.name);
        // Maximum widths are representable even when the current client
        // cannot replay that codec or accept a stream of that length.
        assert_eq!(
            ReplayAccumulator::new(&decoded).is_ok(),
            case.name == "minimum"
        );
    }
    let [pattern, maximum, _] = vectors.cases;
    assert_eq!(maximum.manifest.da_codec_version.0, u32::MAX);
    assert_eq!(maximum.manifest.encoded_length, u64::MAX);
    assert_eq!(&maximum.abi[52..64], &[0xff; 12]);
    assert_eq!(&maximum.abi[96..128], &[0xff; 32]);
    for case in vectors.malformed {
        assert!(BatchManifest::decode(&case.abi).is_err(), "{}", case.reason);
    }
    // Swapping two fields can still produce a well-formed ABI. A verifier
    // must reject the replacement before opening the original batch's Blobs.
    for case in vectors.reordered {
        let changed = BatchManifest::decode(&case.abi)?;
        assert_ne!(changed.id(), pattern.batch_id, "{}", case.reason);

        #[cfg(feature = "kzg")]
        {
            let err = changed
                .bind_replay(
                    pattern.batch_id,
                    (&[], &[]),
                    &metis_da_blob::manifest::PublishedOpening {
                        parent_published_anchor_root: B256::ZERO,
                        proof: Bytes::new(),
                    },
                    0,
                    |_| panic!("visited a different batch"),
                )
                .unwrap_err();
            assert_eq!(err.to_string(), "unexpected batch", "{}", case.reason);
        }
    }
    Ok(())
}

#[cfg(feature = "kzg")]
#[test]
fn validator_reentry_batch() -> Result<()> {
    use metis_da_blob::{BLOB_BYTES, blob_versioned_hash, manifest::MAX_BATCH_BYTES};
    use metis_protocol::{
        normal::{Production, ReplayRecord},
        signature_batch::{append_auth_height, initial_auth_list_commitment},
    };
    use ssz::Encode;
    use std::process::Command;

    fn load(path: &str) -> Result<Vec<u8>> {
        let output = Command::new("gzip").args(["-dc", path]).output()?;
        anyhow::ensure!(output.status.success(), "cannot read {path}");
        Ok(output.stdout)
    }
    let history: serde_json::Value = serde_json::from_slice(&std::fs::read(
        "../../spec/testvectors/production/reentry.json",
    )?)?;
    let manifest: BatchManifest = serde_json::from_value(history["Batch"].clone())?;
    let blob = load("../../spec/testvectors/da/reentry.blob.gz")?;
    let blob: &[u8; BLOB_BYTES] = blob.as_slice().try_into()?;
    let hash = blob_versioned_hash(blob)?;
    let proof = opening(serde_json::from_value(
        history["Genesis"]["ConsensusStateRoot"].clone(),
    )?);
    let mut obligations = Vec::new();
    let mut activated = None;
    let mut count = 0;
    manifest.bind_replay(
        manifest.id(),
        (&[hash], std::slice::from_ref(blob)),
        proof,
        MAX_BATCH_BYTES,
        |inputs| {
            let step = &history["Steps"][count];
            let raw: Bytes = serde_json::from_value(step["Record"].clone())?;
            let signed = ReplayRecord::decode_canonical(&raw)?;
            assert_eq!(inputs.as_ssz_bytes(), signed.replay.as_ssz_bytes());
            let h = inputs.header.height;
            let expected: Vec<B256> = serde_json::from_value(step["AuthStatementRoots"].clone())?;
            let actual = inputs.auth_roots()?;
            assert_eq!(
                actual,
                expected.into_iter().map(|v| v.0).collect::<Vec<_>>()
            );
            match (&inputs.body.production, h) {
                (Production::Auction(a), 1) => assert_eq!(a.bid.sequencer_index, 0),
                (Production::Validator(_), 2 | 3) => assert_eq!(actual.len(), 1),
                (Production::Validator(_), 4) => {
                    // The only dictionary entry opens the PoP, independently
                    // of the one role signature on the self-built record.
                    assert_eq!(signed.signatures.len(), 1);
                    assert_eq!(actual.len(), 2);
                    let keys: Vec<_> = inputs.normal_reveal_keys()?.collect();
                    assert_eq!(keys.len(), 1);
                    let reveal = &signed.key_reveal_witnesses[0];
                    assert_eq!(keys[0], (reveal.reveal.algorithm, reveal.reveal.key_id));
                    activated = Some(keys[0].1);
                }
                (Production::Auction(a), 5) => {
                    assert_eq!(signed.signatures.len(), 2);
                    assert_eq!(actual.len(), 2);
                    assert_eq!((a.bid.sequencer_index, a.bid.amount), (1, 0));
                    assert_eq!(Some(a.bid.sequencer_key_id), activated);
                }
                _ => anyhow::bail!("unexpected source at H{h}"),
            }
            obligations.push((h, actual));
            count += 1;
            Ok(())
        },
    )?;
    assert_eq!(count, 5);
    assert_eq!(
        obligations.iter().map(|(_, r)| r.len()).collect::<Vec<_>>(),
        [2, 1, 1, 2, 2]
    );

    // H4 and H5 each authenticate two statements, with different roles.
    // Recompute the BatchID so rejection requires checking the replay itself.
    let version = metis_protocol::ReplaySchedule::client(manifest.network_instance_id)
        .open_rules(manifest.start_execution_time)?
        .protocol_version;
    let initial = initial_auth_list_commitment(
        manifest.network_instance_id,
        version,
        manifest.start_height,
        manifest.end_height,
        manifest.parent_block_id,
    );
    let commitment = |order: [usize; 5]| {
        obligations
            .iter()
            .zip(order)
            .try_fold(initial, |prior, ((height, _), i)| {
                append_auth_height(prior, *height, &obligations[i].1)
            })
    };
    assert_eq!(commitment([0, 1, 2, 3, 4])?, manifest.auth_list_commitment);
    let changed = BatchManifest {
        auth_list_commitment: commitment([0, 1, 2, 4, 3])?,
        ..manifest
    };
    assert_ne!(changed.id(), manifest.id());
    let err = changed
        .bind_replay(
            changed.id(),
            (&[hash], std::slice::from_ref(blob)),
            proof,
            MAX_BATCH_BYTES,
            |_| Ok(()),
        )
        .unwrap_err();
    assert_eq!(
        err.to_string(),
        "batch replay commitment or terminal identity mismatch"
    );
    Ok(())
}
