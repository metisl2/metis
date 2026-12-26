//! Verify the complete ordered DA inputs of a development settlement.
//! The caller compares stdout with the approved deployment and L1 journal.
use alloy_primitives::B256;
use anyhow::{Context, Result, ensure};
use metis_da_blob::{
    BLOB_BYTES,
    manifest::{BatchManifest, MAX_BATCH_BYTES, PublishedOpening},
    settlement::RangeCommitments,
};
use metis_protocol::{
    ReplaySchedule,
    normal::{Head, NORMAL},
};
use serde::Deserialize;
use std::{
    env,
    fs::File,
    io::{BufReader, Read},
};

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Prepared {
    #[serde(rename = "ID")]
    id: B256,
    #[serde(with = "ExportHead")]
    parent: Head,
    manifest: BatchManifest,
    blob_versioned_hashes: Vec<B256>,
}

fn hash<'de, D: serde::Deserializer<'de>>(d: D) -> Result<[u8; 32], D::Error> {
    Ok(B256::deserialize(d)?.0)
}

#[derive(Deserialize)]
#[serde(remote = "Head", rename_all = "PascalCase")]
struct ExportHead {
    h: u64,
    e: u64,
    time: u64,
    #[serde(rename = "BlockID", deserialize_with = "hash")]
    block_id: [u8; 32],
    #[serde(deserialize_with = "hash")]
    consensus_root: [u8; 32],
    #[serde(deserialize_with = "hash")]
    execution_hash: [u8; 32],
    #[serde(deserialize_with = "hash")]
    execution_root: [u8; 32],
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Inputs {
    prepared: Vec<Prepared>,
    published_openings: Vec<PublishedOpening>,
    #[serde(with = "ExportHead")]
    parent: Head,
    #[serde(with = "ExportHead")]
    post: Head,
    range: B256,
    batch_commitment: B256,
    replay_commitment: B256,
    range_publication_commitment: B256,
}

fn main() -> Result<()> {
    let args: Vec<_> = env::args_os().skip(1).collect();
    let [input, blobs] = args.as_slice() else {
        anyhow::bail!("usage: verify-da <name.inputs.json> <name.blobs>")
    };
    let data: Inputs = serde_json::from_reader(BufReader::new(File::open(input)?))?;
    let manifests: Vec<_> = data.prepared.iter().map(|p| p.manifest.clone()).collect();
    let range = RangeCommitments::from_manifests(&manifests)?;
    let first = &manifests[0];
    let last = &manifests[manifests.len() - 1];
    let schedule = ReplaySchedule::client(range.network);
    ensure!(
        data.published_openings.len() == manifests.len()
            && data.parent == data.prepared[0].parent
            && schedule.plan().version_at(first.start_execution_time)
                == schedule.plan().version_at(last.end_execution_time)
            && data.range == range.range
            && data.batch_commitment == range.batch_commitment
            && data.replay_commitment == range.replay_commitment
            && data.range_publication_commitment == range.range_publication_commitment,
        "unexpected range, endpoint, version or commitment"
    );
    // Retain at most one Batch at a time. There is no aggregate byte or
    // height limit that could exclude a valid large single Batch.
    let mut file = File::open(blobs)?;
    let mut bytes = Vec::new();
    for (index, (p, opening)) in data
        .prepared
        .iter()
        .zip(&data.published_openings)
        .enumerate()
    {
        let post = data
            .prepared
            .get(index + 1)
            .map_or(&data.post, |next| &next.parent);
        bytes.resize(p.manifest.blob_count()? * BLOB_BYTES, 0);
        file.read_exact(&mut bytes)
            .context("incomplete Blob archive")?;
        p.manifest
            .bind_replay_with(
                schedule,
                p.id,
                (&p.blob_versioned_hashes, bytes.as_chunks::<BLOB_BYTES>().0),
                opening,
                MAX_BATCH_BYTES,
                |row| {
                    let parent = &row.body.context.parent;
                    if row.header.height == p.manifest.start_height {
                        ensure!(parent == &p.parent, "Prepared parent differs from replay");
                    }
                    if row.header.height == p.manifest.end_height {
                        // NORMAL's execution root is a State output. CL-only
                        // records keep the execution anchor of their parent.
                        let (e, root) = if row.header.kind == NORMAL {
                            (
                                parent
                                    .e
                                    .checked_add(1)
                                    .context("execution height overflow")?,
                                post.execution_root,
                            )
                        } else {
                            (parent.e, parent.execution_root)
                        };
                        ensure!(
                            row.header.head(e, root) == *post,
                            "Batch endpoint differs from replay"
                        );
                    }
                    Ok(())
                },
            )
            .with_context(|| format!("DA verification failed for {}", p.id))?;
    }
    ensure!(file.read(&mut [0; 1])? == 0, "trailing Blob data");
    println!("{}", serde_json::to_string(&range)?);
    Ok(())
}
