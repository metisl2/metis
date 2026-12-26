use anyhow::{Result, ensure};

/// Decompress exactly one segment. Only compact::preflight can validate
/// record extents, since those depend on the entering Published root.
pub(crate) fn decompress_segment(input: &[u8], limit: usize) -> Result<Vec<u8>> {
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
    Ok(records)
}
