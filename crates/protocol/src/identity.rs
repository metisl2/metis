pub use metis_native_state::{Hash, NetworkInstanceID, keccak256, keccak256_parts};

pub(crate) fn hash_root_with_domain(Hash(root): Hash, Hash(domain): Hash) -> Hash {
    let mut preimage = [0; 64];
    preimage[..32].copy_from_slice(&root);
    preimage[32..].copy_from_slice(&domain);
    keccak256(&preimage)
}
