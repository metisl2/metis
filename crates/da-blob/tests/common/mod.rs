use alloy_eips::eip4844::BYTES_PER_BLOB;

// Test encoder for arbitrary streams, independent of the production decoder.
// The three split bytes are at offsets 31, 63 and 95, even in the first group.
pub fn pack_blob(payload: &[u8]) -> [u8; BYTES_PER_BLOB] {
    let mut blob = [0u8; BYTES_PER_BLOB];
    for (i, &byte) in payload.iter().enumerate() {
        let base = i / 127 * 128;
        match i % 127 {
            31 => {
                blob[base] |= byte & 63;
                blob[base + 32] |= (byte >> 6) << 4;
            }
            63 => {
                blob[base + 32] |= byte & 15;
                blob[base + 96] |= byte >> 4;
            }
            95 => {
                blob[base + 64] |= byte & 63;
                blob[base + 96] |= (byte >> 6) << 4;
            }
            offset => blob[base + offset + 1] = byte,
        }
    }
    blob
}
