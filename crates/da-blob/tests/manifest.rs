use alloy_primitives::{B256, Bytes};
use anyhow::Result;
use metis_da_blob::manifest::{BatchManifest, ReplayAccumulator};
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
        let err = changed
            .bind_replay(pattern.batch_id, (&[], &[]), 0, |_| {
                panic!("visited a different batch")
            })
            .unwrap_err();
        assert_eq!(err.to_string(), "unexpected batch", "{}", case.reason);
    }
    Ok(())
}
