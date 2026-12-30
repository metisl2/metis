use crate::{Hash, keccak256, keccak256_parts};

#[derive(
    ssz_derive::Decode,
    ssz_derive::Encode,
    tree_hash_derive::TreeHash,
    Debug,
    Clone,
    Copy,
    PartialEq,
    Eq,
)]
pub struct ObjectDescriptor {
    pub object_type: u16,
    pub codec_version: u16,
    pub original_length: u64,
    pub original_hash: [u8; 32],
}

pub(crate) fn domain(label: &[u8]) -> [u8; 32] {
    let mut bytes = [0; 32];
    bytes[..label.len()].copy_from_slice(label);
    bytes
}

impl ObjectDescriptor {
    pub fn new(object_type: u16, codec_version: u16, original: &[u8]) -> Self {
        Self {
            object_type,
            codec_version,
            original_length: original.len() as u64,
            original_hash: keccak256_parts(&[&domain(b"METIS_OBJECT"), original]).0,
        }
    }

    fn append(self, data: &mut Vec<u8>) {
        data.extend(self.object_type.to_le_bytes());
        data.extend(self.codec_version.to_le_bytes());
        data.extend(self.original_length.to_le_bytes());
        data.extend(self.original_hash);
    }
}

pub fn payload_commitment(
    auction: Hash,
    candidate: ObjectDescriptor,
    sidecars: &[ObjectDescriptor],
) -> Hash {
    let mut data = domain(b"METIS_PAYLOAD_INPUT").to_vec();
    data.extend(auction.0);
    candidate.append(&mut data);
    data.extend((sidecars.len() as u64).to_le_bytes());
    for descriptor in sidecars {
        descriptor.append(&mut data);
    }
    keccak256(&data)
}
