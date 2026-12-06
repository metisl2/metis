//! Two ordered blobs carrying a complete Raw Replay batch.
use super::{
    BLOB_BYTES, CAPACITY,
    manifest::{BatchManifest, MAX_BATCH_BYTES},
};
use alloy_primitives::{B256, Keccak256};
use anyhow::{Result, ensure};
use metis_protocol::BlockIDDomain;
use ssz::Encode;

// Three 32-byte identifiers, two versioned hashes, final blob length (big endian).
pub const CONTEXT_BYTES: usize = 164;

pub fn public_values(
    context: &[u8],
    manifest: &BatchManifest,
    domain: BlockIDDomain,
    blobs: &[[u8; BLOB_BYTES]; 2],
) -> Result<Vec<u8>> {
    ensure!(context.len() == CONTEXT_BYTES, "invalid pair context");
    let last_len = u32::from_be_bytes(context[160..].try_into()?) as usize;
    ensure!(
        (1..=CAPACITY).contains(&last_len)
            && CAPACITY + last_len == usize::try_from(manifest.encodedLength)?,
        "invalid final blob extent"
    );
    ensure!(
        context[..32] == manifest.networkInstanceId.0
            && manifest.blobVersionedHashes.as_slice()
                == [
                    B256::from_slice(&context[96..128]),
                    B256::from_slice(&context[128..160])
                ],
        "pair manifest differs from opening context"
    );
    let mut records = Keccak256::new();
    let openings = manifest.bind_replay(
        B256::from_slice(&context[64..96]),
        B256::from_slice(&context[32..64]),
        domain,
        blobs,
        MAX_BATCH_BYTES,
        |record| {
            let bytes = record.replay_inputs().as_ssz_bytes();
            records.update(u32::try_from(bytes.len())?.to_le_bytes());
            records.update(&bytes);
            Ok(())
        },
    )?;
    let mut public = context.to_vec();
    for (point, claim) in openings {
        public.extend_from_slice(point.as_slice());
        public.extend_from_slice(claim.as_slice());
    }
    public.extend_from_slice(records.finalize().as_slice());
    Ok(public)
}
