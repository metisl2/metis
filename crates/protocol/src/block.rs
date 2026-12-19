use crate::{Hash, identity::hash_root_with_domain};

/// SSZ hash_tree_root of an unsigned native block header.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct HeaderRoot(pub Hash);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct BlockID(pub Hash);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SignDigest(pub Hash);

pub fn derive_block_id(root: HeaderRoot) -> BlockID {
    BlockID(hash_root_with_domain(
        root.0,
        Hash(crate::payload::domain(b"METIS_BLOCK_ID")),
    ))
}

pub fn derive_sign_digest(root: HeaderRoot) -> SignDigest {
    SignDigest(hash_root_with_domain(
        root.0,
        Hash(crate::payload::domain(b"METIS_BLOCK_SIGN")),
    ))
}
