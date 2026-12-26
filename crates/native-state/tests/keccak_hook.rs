//! The hook of `native-keccak-parts`, as a Guest links it.
#![cfg(feature = "native-keccak-parts")]
use metis_native_state::{KeccakPart, keccak256, keccak256_parts};

/// # Safety
///
/// `parts` holds `count` readable parts, and `output` 32 writable bytes.
#[unsafe(no_mangle)]
unsafe extern "C" fn native_keccak256_parts(
    parts: *const KeccakPart,
    count: usize,
    output: *mut u8,
) {
    let mut input = Vec::new();
    for part in unsafe { std::slice::from_raw_parts(parts, count) } {
        input.extend_from_slice(unsafe { std::slice::from_raw_parts(part.data, part.len) });
    }
    unsafe { output.copy_from_nonoverlapping(keccak256(&input).0.as_ptr(), 32) };
}

#[test]
fn parts_hash_as_their_concatenation() {
    let payload: Vec<_> = (0..1 << 20).map(|i| i as u8).collect();
    for len in [0, 1, 135, 136, 137, 1024, 1 << 20] {
        let payload = &payload[..len];
        for parts in [vec![], vec![payload], vec![b"a", &[], payload, b"z"]] {
            assert_eq!(keccak256_parts(&parts), keccak256(&parts.concat()));
        }
    }
}
