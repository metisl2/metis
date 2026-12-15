//! Ethereum evaluation-form blob binding for the development DA profile.
pub use alloy_eips::eip4844::BYTES_PER_BLOB as BLOB_BYTES;
use alloy_eips::eip4844::{FIELD_ELEMENT_BYTES_USIZE as ELEMENT_BYTES, FIELD_ELEMENTS_PER_BLOB};
use alloy_primitives::{Keccak256, keccak256};
use anyhow::{Result, ensure};
use ark_bls12_381::Fr;
use ark_ff::{AdditiveGroup, BigInteger, FftField, Field, PrimeField, batch_inversion};

const ELEMENTS: usize = FIELD_ELEMENTS_PER_BLOB as usize;
// Metis reserves the first byte of each field element for canonical packing.
pub const CAPACITY: usize = ELEMENTS * (ELEMENT_BYTES - 1);

pub struct Position {
    pub network: [u8; 32],
    pub settlement: [u8; 32],
    pub batch: [u8; 32],
    pub index: u32,
}

pub struct BoundBlob {
    pub point: [u8; 32],
    pub claim: [u8; 32],
    pub payload: Vec<u8>,
}

impl Position {
    /// The caller supplies the authenticated Manifest position and encoded byte count.
    pub fn bind(
        &self,
        blob: &[u8; BLOB_BYTES],
        versioned_hash: [u8; 32],
        used: usize,
    ) -> Result<BoundBlob> {
        ensure!(
            (1..=CAPACITY).contains(&used),
            "invalid blob payload length"
        );
        let mut transcript = Keccak256::new();
        transcript.update(keccak256(b"METIS_KZG_BINDING_V1"));
        transcript.update(self.network);
        transcript.update(self.settlement);
        transcript.update(self.batch);
        transcript.update(self.index.to_be_bytes());
        transcript.update(versioned_hash);
        transcript.update(keccak256(blob));
        let mut wide = [0; 64];
        for (counter, half) in wide.as_chunks_mut::<32>().0.iter_mut().enumerate() {
            let mut tagged = transcript.clone();
            tagged.update([counter as u8]);
            tagged.finalize_into_array(half);
        }
        let point = Fr::from_be_bytes_mod_order(&wide);
        let mut values = Vec::with_capacity(ELEMENTS);
        let mut payload = Vec::with_capacity(used);
        for element in blob.as_chunks::<ELEMENT_BYTES>().0 {
            let n = (used - payload.len()).min(ELEMENT_BYTES - 1);
            ensure!(
                element[0] == 0 && element[1 + n..].iter().all(|&b| b == 0),
                "invalid blob element or padding"
            );
            values.push(Fr::from_be_bytes_mod_order(element));
            payload.extend_from_slice(&element[1..1 + n]);
        }
        Ok(BoundBlob {
            point: encode(point),
            claim: encode(evaluate(&values, point)),
            payload,
        })
    }
}

fn encode(value: Fr) -> [u8; 32] {
    value
        .into_bigint()
        .to_bytes_be()
        .try_into()
        .expect("BLS scalar width")
}

// Barycentric evaluation in Ethereum's bit-reversed order.
fn evaluate(values: &[Fr], point: Fr) -> Fr {
    let omega = Fr::get_root_of_unity(ELEMENTS as u64).expect("4096th root of unity");
    let mut roots = vec![Fr::ZERO; ELEMENTS];
    let mut root = Fr::ONE;
    for i in 0..ELEMENTS {
        let index = i.reverse_bits() >> (usize::BITS - ELEMENTS.ilog2());
        if point == root {
            return values[index];
        }
        roots[index] = root;
        root *= omega;
    }
    let mut denominators: Vec<_> = roots.iter().map(|&r| point - r).collect();
    batch_inversion(&mut denominators);
    let sum: Fr = values
        .iter()
        .zip(roots)
        .zip(denominators)
        .map(|((&v, r), inv)| v * r * inv)
        .sum();
    sum * (point.pow([ELEMENTS as u64]) - Fr::ONE) / Fr::from(ELEMENTS as u64)
}

pub const SEGMENT_CONTEXT_BYTES: usize = 136;

/// Public context for a single-blob segment: network, settlement, BatchID,
/// position, versioned hash and encoded length. Outputs append z/y and the record stream digest.
pub fn segment_public_values(context: &[u8], blob: &[u8; BLOB_BYTES]) -> Result<Vec<u8>> {
    ensure!(
        context.len() == SEGMENT_CONTEXT_BYTES,
        "invalid opening context"
    );
    let pos = Position {
        network: context[..32].try_into()?,
        settlement: context[32..64].try_into()?,
        batch: context[64..96].try_into()?,
        index: u32::from_be_bytes(context[96..100].try_into()?),
    };
    let encoded_len = u32::from_be_bytes(context[132..].try_into()?) as usize;
    let bound = pos.bind(blob, context[100..132].try_into()?, encoded_len)?;
    let header = bound
        .payload
        .get(..26)
        .ok_or_else(|| anyhow::anyhow!("short segment header"))?;
    let segment_bytes = u32::from_le_bytes(header[..4].try_into()?);
    let frame_bytes = u64::from_le_bytes(header[18..26].try_into()?);
    ensure!(
        u64::from(segment_bytes).checked_sub(22) == Some(frame_bytes),
        "expected exactly one segment"
    );
    use ssz::Encode;
    let mut records = Keccak256::new();
    manifest::visit_proven_stream(&bound.payload, manifest::MAX_BATCH_BYTES, |record| {
        let raw = record.as_ssz_bytes();
        records.update(u32::try_from(raw.len())?.to_le_bytes());
        records.update(raw);
        Ok(())
    })?;
    let mut public = context.to_vec();
    public.extend_from_slice(&bound.point);
    public.extend_from_slice(&bound.claim);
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
        count > 0 && raw_len <= limit as u64 && encoded_len == frame.len() as u64,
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
mod tests {
    use super::*;
    use alloy_primitives::hex;

    #[test]
    fn sparse_vector() {
        let vector: serde_json::Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/da/blob-position.json"
        ))
        .unwrap();
        let hash = |name: &str| -> [u8; 32] {
            hex::decode(vector[name].as_str().unwrap().strip_prefix("0x").unwrap())
                .unwrap()
                .try_into()
                .unwrap()
        };
        let pos = Position {
            network: hash("network"),
            settlement: hash("settlement"),
            batch: hash("batch"),
            index: vector["index"].as_u64().unwrap() as u32,
        };
        let mut blob = [0; BLOB_BYTES];
        blob[127] = 7;
        let bound = pos.bind(&blob, hash("versionedHash"), 124).unwrap();
        assert_eq!(bound.point, hash("z"));
        assert_eq!(bound.claim, hash("y"));
        assert_eq!(bound.payload[123], 7);
        assert!(pos.bind(&blob, hash("versionedHash"), 123).is_err());
        let mut values = vec![Fr::ZERO; ELEMENTS];
        values[3] = Fr::from(7);
        let omega = Fr::get_root_of_unity(ELEMENTS as u64).unwrap();
        assert_eq!(evaluate(&values, omega.pow([3072])), Fr::from(7));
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
    }
}

pub mod manifest;
pub mod pair;
pub mod settlement;
