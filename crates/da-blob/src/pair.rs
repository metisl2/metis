//! Two ordered blobs carrying a complete Proven Replay batch.
use super::{
    BLOB_BYTES, CAPACITY,
    manifest::{BatchManifest, MAX_BATCH_BYTES, PublishedOpening},
};
use alloy_primitives::{B256, Keccak256};
use anyhow::{Result, ensure};
use ssz::Encode;

// Three 32-byte identifiers, two versioned hashes, final blob length (big endian).
pub const CONTEXT_BYTES: usize = 164;

pub fn public_values(
    schedule: metis_protocol::ReplaySchedule<'_>,
    context: &[u8],
    manifest: &BatchManifest,
    opening: &PublishedOpening,
    blobs: &[[u8; BLOB_BYTES]; 2],
) -> Result<Vec<u8>> {
    ensure!(context.len() == CONTEXT_BYTES, "invalid pair context");
    let last_len = u32::from_be_bytes(context[160..].try_into()?) as usize;
    ensure!(
        (1..=CAPACITY).contains(&last_len)
            && CAPACITY + last_len == usize::try_from(manifest.encoded_length)?,
        "invalid final blob extent"
    );
    ensure!(
        context[..32] == manifest.network_instance_id.0,
        "pair manifest differs from DA context"
    );
    let hashes = [
        B256::from_slice(&context[96..128]),
        B256::from_slice(&context[128..160]),
    ];
    let mut records = Keccak256::new();
    manifest.bind_replay_with(
        schedule,
        B256::from_slice(&context[64..96]),
        (&hashes, blobs),
        opening,
        MAX_BATCH_BYTES,
        |record| {
            let bytes = record.as_ssz_bytes();
            records.update(u32::try_from(bytes.len())?.to_le_bytes());
            records.update(&bytes);
            Ok(())
        },
    )?;
    let mut public = context.to_vec();
    public.extend_from_slice(records.finalize().as_slice());
    Ok(public)
}
