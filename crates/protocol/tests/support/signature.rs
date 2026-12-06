use metis_protocol::keccak256;

pub fn verify_native_signature(expected: &[u8], digest: &[u8; 32], raw: &[u8]) -> bool {
    use ml_dsa::{KeyInit, MlDsa65, Signature, Verifier, VerifyingKey};
    let Ok(public_key) = VerifyingKey::<MlDsa65>::new_from_slice(expected) else {
        return false;
    };
    Signature::<MlDsa65>::try_from(raw).is_ok_and(|sig| public_key.verify(digest, &sig).is_ok())
}

pub fn verifies(tag: &[u8], object: [u8; 32], raw: &[u8], expected: &[u8]) -> bool {
    let mut domain = [0; 32];
    domain[..tag.len()].copy_from_slice(tag);
    let msg = keccak256(&[object, domain].concat());
    verify_native_signature(expected, &msg.0, raw)
}
pub fn signature(tag: &[u8], object: [u8; 32], raw: &[u8], expected: &[u8]) {
    assert!(verifies(tag, object, raw, expected));
}
