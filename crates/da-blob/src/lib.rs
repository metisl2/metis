//! Canonical Ethereum blobs bound to the V1 DA stream.
pub use alloy_eips::eip4844::BYTES_PER_BLOB as BLOB_BYTES;
use alloy_eips::eip4844::{FIELD_ELEMENT_BYTES_USIZE as ELEMENT_BYTES, FIELD_ELEMENTS_PER_BLOB};
#[cfg(feature = "kzg")]
use alloy_primitives::{B256, Keccak256};
use anyhow::{Result, ensure};

const ELEMENTS: usize = FIELD_ELEMENTS_PER_BLOB as usize;
const ELEMENTS_PER_GROUP: usize = 4;
const GROUP_BYTES: usize = ELEMENTS_PER_GROUP * ELEMENT_BYTES;
const PAYLOAD_PER_GROUP: usize = 127;
pub const CAPACITY: usize = ELEMENTS / ELEMENTS_PER_GROUP * PAYLOAD_PER_GROUP;

/// Recompute the commitment to all 4,096 Ethereum field elements with the
/// standard trusted setup. The Host cannot substitute either the commitment
/// or the trusted setup. EIP-4844 replaces byte 0 of SHA-256 with 0x01.
#[cfg(feature = "kzg")]
pub fn blob_versioned_hash(blob: &[u8; BLOB_BYTES]) -> Result<B256> {
    use alloy_eips::eip4844::{AsCkzg, Blob, env_settings::EnvKzgSettings, kzg_to_versioned_hash};
    let encoded: &Blob = blob.as_slice().try_into()?;
    let settings = EnvKzgSettings::Default;
    let commitment = settings.get().blob_to_kzg_commitment(encoded.as_ckzg())?;
    Ok(kzg_to_versioned_hash(commitment.to_bytes().as_ref()))
}

/// Each group carries four 31-byte tails and three bytes split over the
/// prefixes. Check the last partial group in logical order, after decoding.
/// The Blob itself is not authenticated here.
pub fn unpack_payload(blob: &[u8; BLOB_BYTES], used: usize) -> Result<Vec<u8>> {
    ensure!(
        (1..=CAPACITY).contains(&used),
        "invalid blob payload length"
    );
    let groups = used.div_ceil(PAYLOAD_PER_GROUP);
    let (encoded, unused) = blob.split_at(groups * GROUP_BYTES);
    ensure!(unused.iter().all(|&b| b == 0), "nonzero blob padding");
    let mut payload = Vec::with_capacity(groups * PAYLOAD_PER_GROUP);
    for group in encoded.as_chunks::<GROUP_BYTES>().0 {
        let (a, b, c, d) = (group[0], group[32], group[64], group[96]);
        ensure!((a | b | c | d) & 0xc0 == 0, "invalid blob element");
        payload.extend_from_slice(&group[1..32]);
        payload.push(a | ((b & 0x30) << 2));
        payload.extend_from_slice(&group[33..64]);
        payload.push((b & 0x0f) | ((d & 0x0f) << 4));
        payload.extend_from_slice(&group[65..96]);
        payload.push(c | ((d & 0x30) << 2));
        payload.extend_from_slice(&group[97..]);
    }
    ensure!(
        payload[used..].iter().all(|&b| b == 0),
        "nonzero blob padding"
    );
    payload.truncate(used);
    Ok(payload)
}

#[cfg(feature = "kzg")]
fn unpack_blob(blob: &[u8; BLOB_BYTES], expected: B256, used: usize) -> Result<Vec<u8>> {
    let payload = unpack_payload(blob, used)?;
    ensure!(
        blob_versioned_hash(blob)? == expected,
        "Blob KZG commitment differs from versioned hash"
    );
    Ok(payload)
}

pub const SEGMENT_CONTEXT_BYTES: usize = 136;

/// Public context for a single-blob segment: network, settlement, BatchID,
/// position, versioned hash and encoded length. Append the record stream digest.
#[cfg(feature = "kzg")]
pub fn segment_public_values(
    schedule: metis_protocol::ReplaySchedule<'_>,
    context: &[u8],
    manifest: &manifest::BatchManifest,
    blob: &[u8; BLOB_BYTES],
) -> Result<Vec<u8>> {
    ensure!(
        context.len() == SEGMENT_CONTEXT_BYTES,
        "invalid segment context"
    );
    ensure!(
        context[..32] == schedule.network().0 && context[96..100] == [0; 4],
        "unexpected segment network or position"
    );
    let encoded_len = u32::from_be_bytes(context[132..].try_into()?) as usize;
    ensure!(
        encoded_len >= 26 && u64::try_from(encoded_len)? == manifest.encoded_length,
        "unexpected segment extent"
    );
    // The entire segment header fits in the payload of the first field.
    // bind_replay_with authenticates this same Blob and all remaining data.
    let header = &blob[1..27];
    let segment_bytes = u32::from_le_bytes(header[..4].try_into()?);
    let frame_bytes = u64::from_le_bytes(header[18..26].try_into()?);
    ensure!(
        u64::from(segment_bytes).checked_sub(22) == Some(frame_bytes),
        "expected exactly one segment"
    );
    use ssz::Encode;
    let mut records = Keccak256::new();
    manifest.bind_replay_with(
        schedule,
        B256::from_slice(&context[64..96]),
        (
            &[B256::from_slice(&context[100..132])],
            std::slice::from_ref(blob),
        ),
        manifest::MAX_BATCH_BYTES,
        |record| {
            let raw = record.as_ssz_bytes();
            records.update(u32::try_from(raw.len())?.to_le_bytes());
            records.update(raw);
            Ok(())
        },
    )?;
    let mut public = context.to_vec();
    public.extend_from_slice(records.finalize().as_slice());
    Ok(public)
}

/// Decode one framed record stream under the caller's authenticated raw-size and window limit.
pub fn decode_segment(input: &[u8], limit: usize) -> Result<Vec<u8>> {
    use ruzstd::decoding::StreamingDecoder;
    use std::io::Read;
    ensure!(input.len() >= 22, "truncated segment");
    let codec = u16::from_le_bytes(input[..2].try_into()?);
    let count = u32::from_le_bytes(input[2..6].try_into()?);
    let raw_len = u64::from_le_bytes(input[6..14].try_into()?);
    let encoded_len = u64::from_le_bytes(input[14..22].try_into()?);
    let frame = &input[22..];
    ensure!(
        count > 0
            && u64::from(count) <= raw_len / 5
            && raw_len <= limit as u64
            && encoded_len == frame.len() as u64,
        "invalid segment extent"
    );
    let records = match codec {
        0 => {
            ensure!(raw_len == encoded_len, "invalid NONE segment length");
            frame.to_vec()
        }
        1 => {
            // RFC 8878 §3.1.1.1 places the descriptor after the four-byte magic number.
            const FRAME_DESCRIPTOR_OFFSET: usize = 4;
            const RESERVED_BIT: u8 = 0x08;
            const DICTIONARY_ID_FLAG_MASK: u8 = 0x03;
            const CONTENT_SIZE_OR_SINGLE_SEGMENT_MASK: u8 = 0xe0;
            let descriptor = *frame
                .get(FRAME_DESCRIPTOR_OFFSET)
                .ok_or_else(|| anyhow::anyhow!("truncated Zstd frame descriptor"))?;
            ensure!(descriptor & RESERVED_BIT == 0, "reserved Zstd frame bit");
            ensure!(
                descriptor & DICTIONARY_ID_FLAG_MASK == 0,
                "unsupported Zstd frame dictionary"
            );
            let mut decoder = StreamingDecoder::new_with_max_window_size(frame, limit as u64)?;
            ensure!(
                descriptor & CONTENT_SIZE_OR_SINGLE_SEGMENT_MASK == 0
                    || decoder.decoder.content_size() == raw_len,
                "frame content size differs from segment"
            );
            let mut out = Vec::new();
            (&mut decoder)
                .take(raw_len.saturating_add(1))
                .read_to_end(&mut out)?;
            let (tail, state) = decoder.into_parts();
            ensure!(
                tail.is_empty() && state.is_finished(),
                "trailing or incomplete Zstd frame"
            );
            if let Some(check) = state.get_checksum_from_data() {
                ensure!(
                    state.get_calculated_checksum() == Some(check),
                    "frame checksum"
                );
            }
            out
        }
        _ => anyhow::bail!("unknown segment codec"),
    };
    ensure!(
        records.len() as u64 == raw_len,
        "decompressed length mismatch"
    );
    let mut cursor = records.as_slice();
    for _ in 0..count {
        let (prefix, rest) = cursor
            .split_at_checked(4)
            .ok_or_else(|| anyhow::anyhow!("truncated record length"))?;
        let len = u32::from_le_bytes(prefix.try_into()?) as usize;
        ensure!(len > 0 && len <= rest.len(), "invalid record extent");
        cursor = &rest[len..];
    }
    ensure!(cursor.is_empty(), "trailing record bytes");
    Ok(records)
}

#[cfg(test)]
#[path = "../tests/common/mod.rs"]
mod common;
mod compact;

#[cfg(test)]
mod tests {
    use super::*;
    use alloy_primitives::hex;

    #[test]
    fn packing_vectors() -> anyhow::Result<()> {
        #[derive(serde::Deserialize)]
        struct Invalid {
            length: usize,
            offset: usize,
            value: u8,
            error: String,
        }
        #[derive(serde::Deserialize)]
        struct Cases {
            input: alloy_primitives::Bytes,
            packed: alloy_primitives::Bytes,
            lengths: Vec<usize>,
            invalid: Vec<Invalid>,
        }
        let cases: Cases = serde_json::from_str(include_str!(
            "../../../spec/testvectors/da/blob-packing.json"
        ))?;
        let mut blob = [0; BLOB_BYTES];
        blob[..128].copy_from_slice(&cases.packed);
        assert_eq!(unpack_payload(&blob, 127)?, cases.input.as_ref());
        assert_eq!(common::pack_blob(&cases.input), blob);
        assert!(unpack_payload(&blob, 0).is_err());
        assert!(unpack_payload(&blob, 130_049).is_err());
        for len in cases.lengths {
            let input = vec![0xff; len];
            for chunk in input.chunks(130_048) {
                assert_eq!(
                    unpack_payload(&common::pack_blob(chunk), chunk.len())?,
                    chunk
                );
            }
        }
        for case in cases.invalid {
            let mut bad = [0; BLOB_BYTES];
            bad[case.offset] = case.value;
            assert_eq!(
                unpack_payload(&bad, case.length).unwrap_err().to_string(),
                case.error,
                "offset {}",
                case.offset
            );
        }
        Ok(())
    }

    #[cfg(feature = "kzg")]
    #[test]
    fn sparse_vector() {
        let vector: serde_json::Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/da/blob-position.json"
        ))
        .unwrap();
        let hash: B256 = serde_json::from_value(vector["versionedHash"].clone()).unwrap();
        let mut blob = [0; BLOB_BYTES];
        blob[127] = 7;
        assert_eq!(blob_versioned_hash(&blob).unwrap(), hash);
        assert_eq!(
            alloy_primitives::keccak256(blob.as_slice()),
            serde_json::from_value::<B256>(vector["digest"].clone()).unwrap()
        );
        assert_eq!(unpack_blob(&blob, hash, 127).unwrap()[126], 7);
        assert!(unpack_blob(&blob, hash, 126).is_err());
        // Corrupting a used payload byte must fail even when padding is canonical.
        blob[127] ^= 1;
        assert!(unpack_blob(&blob, hash, 127).is_err());
        // A valid KZG commitment to an invalid field encoding is insufficient.
        blob[0] = 0x40;
        assert!(unpack_blob(&blob, blob_versioned_hash(&blob).unwrap(), 127).is_err());
        // The same prefix bit is payload at length 32 and padding at 31.
        blob.fill(0);
        blob[0] = 1;
        let hash = blob_versioned_hash(&blob).unwrap();
        assert_eq!(unpack_blob(&blob, hash, 32).unwrap()[31], 1);
        assert!(unpack_blob(&blob, hash, 31).is_err());
    }

    #[test]
    fn single_blob_can_expand_beyond_blob_capacity() -> anyhow::Result<()> {
        use ruzstd::encoding::{CompressionLevel, compress_to_vec};
        use ssz::Encode;
        let v: serde_json::Value =
            serde_json::from_str(include_str!("../../../spec/testvectors/da/compact.json"))?;
        let mut raw = vec![];
        let count = 5;
        for i in 0..count {
            let row = &v["matrix"][i];
            let mut record = alloy_primitives::hex::decode(row["next"].as_str().unwrap())?;
            if i == count - 1 {
                record.resize(
                    record.len() + v["large"]["tailLength"].as_u64().unwrap() as usize,
                    v["large"]["fill"].as_u64().unwrap() as u8,
                );
            } else {
                let ssz = alloy_primitives::hex::decode(row["ssz"].as_str().unwrap())?;
                record.extend(&ssz[u32::from_le_bytes(ssz[189..193].try_into()?) as usize..]);
            }
            raw.extend(u32::try_from(record.len())?.to_le_bytes());
            raw.extend(record);
        }
        let compressed = compress_to_vec(raw.as_slice(), CompressionLevel::Fastest);
        let mut segments = Vec::new();
        segments.extend(1u16.to_le_bytes());
        segments.extend(u32::try_from(count)?.to_le_bytes());
        segments.extend(u64::try_from(raw.len())?.to_le_bytes());
        segments.extend(u64::try_from(compressed.len())?.to_le_bytes());
        segments.extend(compressed);
        let stream = manifest::encode_proven_stream(&segments, &Default::default())?;
        assert!(raw.len() > CAPACITY && stream.len() <= CAPACITY);
        let blob = common::pack_blob(&stream);
        #[cfg(feature = "kzg")]
        assert!(unpack_blob(&blob, blob_versioned_hash(&blob)?, stream.len()).is_ok());
        let payload = unpack_payload(&blob, stream.len())?;
        let mut records = alloy_primitives::Keccak256::new();
        let mut height = 0;
        manifest::visit_proven_stream(&payload, manifest::MAX_BATCH_BYTES, |record| {
            height += 1;
            assert_eq!(record.header.height, height);
            let bytes = record.as_ssz_bytes();
            records.update(u32::try_from(bytes.len())?.to_le_bytes());
            records.update(bytes);
            Ok(())
        })?;
        assert_eq!(height, 5);
        assert_eq!(
            records.finalize(),
            serde_json::from_value::<alloy_primitives::B256>(v["large"]["digest"].clone())?
        );
        Ok(())
    }

    #[test]
    fn zstd_enforces_frame_constraints() {
        // zstd --stdout --check --stream-size=5, with input [1, 0, 0, 0, 42].
        let frame = hex::decode("28b52ffd2405290000010000002a50c1bfe9").unwrap();
        let record = [1, 0, 0, 0, 42];
        let mut segment = Vec::new();
        segment.extend_from_slice(&1u16.to_le_bytes());
        segment.extend_from_slice(&1u32.to_le_bytes());
        segment.extend_from_slice(&5u64.to_le_bytes());
        segment.extend_from_slice(&(frame.len() as u64).to_le_bytes());
        let start = segment.len();
        segment.extend_from_slice(&frame);
        assert_eq!(decode_segment(&segment, CAPACITY).unwrap(), record);
        for (index, value, expected) in [
            (4, 0x2c, "reserved Zstd frame bit"),
            (4, 0x25, "unsupported Zstd frame dictionary"),
            (5, 6, "frame content size differs from segment"),
            (frame.len() - 1, 0, "frame checksum"),
        ] {
            let mut bad = segment.clone();
            bad[start + index] = value;
            assert_eq!(
                decode_segment(&bad, CAPACITY).unwrap_err().to_string(),
                expected
            );
        }

        // A non-single-segment frame with no content size and a 1 KiB window.
        segment[start + 4..start + 6].copy_from_slice(&[0x04, 0]);
        assert_eq!(decode_segment(&segment, 1024).unwrap(), record);
        assert!(matches!(
            decode_segment(&segment, 1023)
                .unwrap_err()
                .downcast_ref::<ruzstd::decoding::errors::FrameDecoderError>(),
            Some(ruzstd::decoding::errors::FrameDecoderError::WindowSizeTooBig { .. })
        ));
    }

    #[test]
    fn segment_requires_exact_record_stream() {
        let mut segment = vec![0; 22];
        segment[2..6].copy_from_slice(&1u32.to_le_bytes());
        segment[6..14].copy_from_slice(&5u64.to_le_bytes());
        segment[14..22].copy_from_slice(&5u64.to_le_bytes());
        segment.extend_from_slice(&[1, 0, 0, 0, 42]);
        assert_eq!(decode_segment(&segment, CAPACITY).unwrap(), &segment[22..]);
        for (offset, replacement) in [(0, 2), (2, 2), (6, 6), (14, 6), (22, 0), (22, 2)] {
            let mut wrong = segment.clone();
            wrong[offset] = replacement;
            assert!(decode_segment(&wrong, CAPACITY).is_err());
        }
        for extra in [0, 1] {
            let size = (16 << 20) + extra;
            let mut segment = vec![0; 22];
            segment[2..6].copy_from_slice(&2u32.to_le_bytes());
            segment[6..22].copy_from_slice(&(size as u64).to_le_bytes().repeat(2));
            for length in [8 << 20, (8 << 20) + extra] {
                segment.extend(((length - 4) as u32).to_le_bytes());
                segment.resize(segment.len() + length - 4, 0);
            }
            assert_eq!(decode_segment(&segment, 16 << 20).is_ok(), extra == 0);
        }
    }
}

pub mod manifest;
#[cfg(feature = "kzg")]
pub mod pair;
pub mod settlement;
