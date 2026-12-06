use metis_protocol::{keccak256, verify_native_signature};

pub fn verifies(tag: &[u8], object: [u8; 32], raw: &[u8], expected: &[u8]) -> bool {
    let mut domain = [0; 32];
    domain[..tag.len()].copy_from_slice(tag);
    let msg = keccak256(&[object, domain].concat());
    verify_native_signature(expected, &msg.0, raw)
}
pub fn signature(tag: &[u8], object: [u8; 32], raw: &[u8], expected: &[u8]) {
    assert!(verifies(tag, object, raw, expected));
}
