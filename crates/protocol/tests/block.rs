use alloy_primitives::hex;
use metis_protocol::{
    BlockID, BlockIDDomain, BlockSigningDomain, Hash, HeaderRoot, SignDigest, derive_block_id,
    derive_sign_digest,
};
use serde::Deserialize;

#[derive(Deserialize)]
struct Vector {
    name: String,
    header_root: String,
    block_id_domain: String,
    block_signing_domain: String,
    block_id: String,
    sign_digest: String,
}

fn parse(s: &str) -> Hash {
    assert_eq!(s.len(), 64);
    Hash(std::array::from_fn(|i| {
        u8::from_str_radix(&s[2 * i..2 * i + 2], 16).unwrap()
    }))
}

#[test]
fn block_digests() {
    let vectors: Vec<Vector> =
        serde_json::from_str(include_str!("../../../spec/testvectors/block.json")).unwrap();
    for v in vectors {
        let root = HeaderRoot(parse(&v.header_root));
        assert_eq!(
            derive_block_id(root, BlockIDDomain(parse(&v.block_id_domain))),
            BlockID(parse(&v.block_id)),
            "{}",
            v.name
        );
        assert_eq!(
            derive_sign_digest(root, BlockSigningDomain(parse(&v.block_signing_domain))),
            SignDigest(parse(&v.sign_digest)),
            "{}",
            v.name
        );
    }
}

#[test]
fn keccak256_vectors() {
    #[derive(Deserialize)]
    struct HashVector {
        input_hex: String,
        digest: String,
    }
    let vectors: Vec<HashVector> =
        serde_json::from_str(include_str!("../../../spec/testvectors/keccak256.json")).unwrap();
    for v in vectors {
        let input = hex::decode(&v.input_hex).unwrap();
        assert_eq!(
            metis_protocol::keccak256(&input),
            parse(&v.digest),
            "{}",
            v.input_hex
        );
    }
}

#[test]
fn result_header_vector() {
    use metis_protocol::normal::Header;
    use ssz::Encode;
    use tree_hash::TreeHash;
    let v: serde_json::Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/result-header.json")).unwrap();
    let h = Header {
        network_id: [1; 32],
        kind: 2,
        height: 3,
        time: 6,
        parent_id: [7; 32],
        consensus_root: [9; 32],
        execution_hash: [11; 32],
        body_root: [12; 32],
    };
    let wire = h.as_ssz_bytes();
    assert_eq!(wire.len(), 177);
    assert_eq!(hex::encode(wire), v["ssz"]);
    let root = HeaderRoot(Hash(h.tree_hash_root().0));
    assert_eq!(hex::encode(root.0.0), v["header_root"]);
    let domain = |tag: &[u8]| {
        let mut bytes = [0; 32];
        bytes[..tag.len()].copy_from_slice(tag);
        Hash(bytes)
    };
    assert_eq!(
        hex::encode(
            derive_block_id(root, BlockIDDomain(domain(b"METIS_BLOCK_ID")))
                .0
                .0
        ),
        v["block_id"]
    );
    assert_eq!(
        hex::encode(
            derive_sign_digest(root, BlockSigningDomain(domain(b"METIS_BLOCK_SIGN")))
                .0
                .0
        ),
        v["sign_digest"]
    );
}
